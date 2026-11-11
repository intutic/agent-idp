package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// TestMain doubles as the fake harness the supervisor tests run: with BRIDGE_TEST_HARNESS set,
// the test binary serves an agent card on BRIDGE_TEST_ADDR and exits when asked to (/die), or on
// its own shortly after starting (die-soon).
func TestMain(m *testing.M) {
	switch os.Getenv("BRIDGE_TEST_HARNESS") {
	case "":
		os.Exit(m.Run())
	case "die-soon":
		time.AfterFunc(300*time.Millisecond, func() { os.Exit(3) })
	}
	mux := http.NewServeMux()
	mux.Handle("/", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(a2asrv.AgentExecutorFunc((&fakeHarness{}).execute))))
	mux.HandleFunc("/.well-known/agent-card.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	mux.HandleFunc("/die", func(http.ResponseWriter, *http.Request) { os.Exit(4) })
	_ = http.ListenAndServe(os.Getenv("BRIDGE_TEST_ADDR"), mux) //nolint:gosec // test double
	os.Exit(1)
}

func childHarness(t *testing.T, mode string) (*supervisor, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	env := append(os.Environ(), "BRIDGE_TEST_HARNESS="+mode, "BRIDGE_TEST_ADDR="+addr)
	s := newSupervisor([]string{os.Args[0]}, env, "http://"+addr+"/", 10*time.Second)
	s.backoff = 10 * time.Millisecond
	return s, "http://" + addr + "/"
}

func TestSupervisorRestartsADeadHarnessAndHoldsTurnsMeanwhile(t *testing.T) {
	s, url := childHarness(t, "serve")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstReady := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, firstReady) }()
	select {
	case <-firstReady:
	case err := <-done:
		t.Fatalf("the first start failed: %v", err)
	}

	// The harness dies (as a restored PAC-signed process does on arm64 gVisor hosts). Wait for
	// the harness that replaces it, not any ready one: until the supervisor sees the exit, the
	// dying one still counts as ready (found on a loaded CI runner, 2026-10-23).
	wait, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	first, err := s.awaitReady(wait)
	if err != nil {
		t.Fatalf("no first harness: %v", err)
	}
	_, _ = http.Get(url + "die") //nolint:noctx // test
	if _, err := s.awaitNewer(wait, first); err != nil {
		t.Fatalf("no harness after a restart: %v", err)
	}
	resp, err := http.Get(url + ".well-known/agent-card.json") //nolint:noctx // test
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the restarted harness does not answer: %v", err)
	}
	_ = resp.Body.Close()

	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("run = %v, want it to stop with its context", err)
	}
}

func TestSupervisorGivesUpOnACrashLoop(t *testing.T) {
	s, _ := childHarness(t, "die-soon")
	s.crashLoop = 3
	firstReady := make(chan struct{})
	err := s.run(context.Background(), firstReady)
	if err == nil || !strings.Contains(err.Error(), "exited 3 times") {
		t.Fatalf("run = %v, want a crash loop", err)
	}
	select {
	case <-firstReady:
	default:
		t.Error("the harness was ready before it died")
	}
}

func TestExecutorFailsATurnNoHarnessIsReadyFor(t *testing.T) {
	e := newExecutor("http://127.0.0.1:1/", &bearers{})
	e.sup = newSupervisor(nil, nil, "http://127.0.0.1:1/", time.Second) // never started: never ready
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("x")), TaskID: "t", ContextID: "c"}
	events := collect(t, e.Execute(ctx, ec))
	done := events[len(events)-1].(*a2a.TaskStatusUpdateEvent)
	if done.Status.State != a2a.TaskStateFailed || !strings.Contains(text(done.Status.Message.Parts), "not ready") {
		t.Errorf("last event = %#v", done)
	}
}

// A turn that reaches a harness the moment it dies (a restored harness that does not survive
// its restore) is answered by the harness the supervisor starts in its place.
func TestExecutorSendsATurnTheDeadHarnessNeverTookToItsReplacement(t *testing.T) {
	s, url := childHarness(t, "serve")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstReady := make(chan struct{})
	go func() { _ = s.run(ctx, firstReady) }()
	<-firstReady
	e := newExecutor(url, &bearers{})
	e.sup = s
	first, err := s.awaitReady(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = http.Get(url + "die") //nolint:noctx // test
	waitGone(t, s, url, first)
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("still there?")), TaskID: "t", ContextID: "c"}
	events := collect(t, e.Execute(ctx, ec))
	done := events[len(events)-1].(*a2a.TaskStatusUpdateEvent)
	if done.Status.State != a2a.TaskStateCompleted || text(done.Status.Message.Parts) != "echo: still there?" {
		t.Errorf("last event = %#v (%s)", done, text(done.Status.Message.Parts))
	}
}

// waitGone returns once the harness that answered as generation gen no longer accepts connections,
// or a newer one is ready. Until its listener closes, a dying process accepts a turn and drops it
// (EOF), which the bridge rightly does not resend (found on a loaded CI runner, 2026-11-10).
func waitGone(t *testing.T, s *supervisor, url string, gen uint64) {
	t.Helper()
	host := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		replaced := s.ready && s.gen > gen
		s.mu.Unlock()
		if replaced {
			return
		}
		c, err := net.DialTimeout("tcp", host, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
	}
	t.Fatal("the harness never went away")
}

func TestUntaken(t *testing.T) {
	_, err := newExecutor("http://127.0.0.1:1/", &bearers{}).harness.SendMessage(context.Background(), nil,
		&a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("x"))})
	if err == nil || !untaken(err) {
		t.Errorf("a refused connection is a turn no harness took: %v", err)
	}
	if untaken(errors.New("the harness answered with an error")) {
		t.Error("an answer is not an untaken turn")
	}
}
