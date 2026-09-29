package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

// supervisor keeps the harness child running. kagent snapshots the actor with the harness warm
// and resumes it from that snapshot, so the child that answers a turn may be one the bridge
// started in another life; when it dies — a crash, or a restore it did not survive (gVisor on
// arm64 hosts with pointer authentication restores processes with fresh keys, and a restored
// PAC-signed binary then faults: google/gvisor#14856) — the supervisor starts it again and turns
// wait for it, rather than the actor staying unready for good. A child that keeps dying soon
// after starting is a crash loop, and the bridge exits with it.
type supervisor struct {
	command      []string
	env          []string
	url          string        // the harness's base URL, ending in "/"
	readyTimeout time.Duration // how long a start may take to answer the agent card
	// crashLoop: this many consecutive exits, each within minUptime of its start, end the bridge.
	crashLoop int
	minUptime time.Duration
	backoff   time.Duration

	mu      sync.Mutex
	ready   bool
	gen     uint64        // counts the children that became ready
	changed chan struct{} // closed, and replaced, whenever ready or gen changes
	process *os.Process
}

func newSupervisor(command, env []string, url string, readyTimeout time.Duration) *supervisor {
	return &supervisor{command: command, env: env, url: url, readyTimeout: readyTimeout,
		crashLoop: 5, minUptime: 30 * time.Second, backoff: time.Second, changed: make(chan struct{})}
}

// run starts the harness and keeps it running until ctx ends or it crash-loops. firstReady is
// signalled once, when the first start answers (the bridge serves kagent only after that, so
// kagent's snapshot holds a ready harness).
func (s *supervisor) run(ctx context.Context, firstReady chan<- struct{}) error {
	failures := 0
	first := true
	for {
		started := time.Now()
		exited, err := s.start()
		if err != nil {
			return err
		}
		if err := waitReady(ctx, s.url, s.readyTimeout, exited); err != nil {
			s.kill()
			if first {
				return err
			}
			log.Printf("arc-kagent-bridge: restarted harness did not become ready: %v", err)
		} else {
			s.markReady(true)
			if first {
				close(firstReady)
				first = false
			}
			select {
			case err = <-exited:
			case <-ctx.Done():
				s.kill()
				return ctx.Err()
			}
			s.markReady(false)
			log.Printf("arc-kagent-bridge: the harness exited (%v); restarting it", err)
		}
		if time.Since(started) < s.minUptime {
			failures++
		} else {
			failures = 1
		}
		if failures >= s.crashLoop {
			return fmt.Errorf("the harness exited %d times, each within %s of starting", failures, s.minUptime)
		}
		select {
		case <-time.After(s.backoff * time.Duration(failures)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *supervisor) start() (<-chan error, error) {
	child := exec.Command(s.command[0], s.command[1:]...) //nolint:gosec // the Harness's own command
	child.Env = s.env
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		return nil, fmt.Errorf("starting the harness %v: %w", s.command, err)
	}
	s.mu.Lock()
	s.process = child.Process
	s.mu.Unlock()
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	return exited, nil
}

func (s *supervisor) markReady(ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ready = ready
	if ready {
		s.gen++
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// awaitReady returns the generation of the ready harness once there is one, or ctx's error.
func (s *supervisor) awaitReady(ctx context.Context) (uint64, error) {
	return s.awaitNewer(ctx, 0)
}

// awaitNewer waits for a ready harness started after generation gen — the one that replaced a
// harness that died under a turn — or ctx's error.
func (s *supervisor) awaitNewer(ctx context.Context, gen uint64) (uint64, error) {
	for {
		s.mu.Lock()
		ready, current, changed := s.ready, s.gen, s.changed
		s.mu.Unlock()
		if ready && current > gen {
			return current, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, fmt.Errorf("the harness is not ready: %w", ctx.Err())
		}
	}
}

func (s *supervisor) signal(sig os.Signal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.process != nil {
		_ = s.process.Signal(sig)
	}
}

func (s *supervisor) kill() { s.signal(os.Kill) }

// waitReady waits until the harness answers its agent card, the contract's readiness signal.
func waitReady(ctx context.Context, harnessURL string, timeout time.Duration, exited <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, harnessURL+".well-known/agent-card.json", nil)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case err := <-exited:
			return fmt.Errorf("the harness exited before it was ready: %v", err)
		case <-ctx.Done():
			return errors.New("the harness did not answer its agent card within " + timeout.String())
		case <-time.After(250 * time.Millisecond):
		}
	}
}
