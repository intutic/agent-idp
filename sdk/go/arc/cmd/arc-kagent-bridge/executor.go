package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// executor runs each turn kagent hands the runtime on the harness child: it reports the task
// submitted, streams the message to the harness over A2A v1.0 JSON-RPC (in the instance's own
// context, with the session header the harness forwards on its model calls), relays the steps
// the harness reports on the way (ARC v0.3 §5: working status updates, re-homed into kagent's
// task), and completes the task with the harness's answer — every event in the task and context
// kagent assigned, which it rejects any other of. kagent's app wraps it with the task store it
// writes each task to.
type executor struct {
	harness a2aclient.Transport
	keys    *bearers
	// sup, when set, holds a turn until the harness is ready, and sends it again to the harness
	// that replaced one that died under it (supervisor.go).
	sup *supervisor

	mu      sync.Mutex
	running map[a2a.TaskID]*turn
}

// turn is a running task's handle for Cancel: the harness's own task id once its stream named
// it, and the turn's context.
type turn struct {
	harnessTask a2a.TaskID
	stop        context.CancelFunc
}

func newExecutor(harnessURL string, keys *bearers) *executor {
	return &executor{harness: a2aclient.NewJSONRPCTransport(harnessURL, &http.Client{}), keys: keys,
		running: map[a2a.TaskID]*turn{}}
}

var _ a2asrv.AgentExecutor = (*executor)(nil)

func (e *executor) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
			return
		}
		// The instance is one conversation: its context is the session the harness reports on
		// its model calls, and the bearer the call arrived with is that session's model key.
		session := ec.ContextID
		if v, ok := ec.ServiceParams.Get("authorization"); ok && len(v) > 0 {
			e.keys.set(session, v[0])
			defer e.keys.drop(session)
		}
		msg := a2a.NewMessage(a2a.MessageRoleUser)
		if ec.Message != nil {
			msg.ID, msg.Parts = ec.Message.ID, ec.Message.Parts
		}
		msg.ContextID = ec.ContextID
		turnCtx, stop := context.WithCancel(ctx)
		defer stop()
		t := &turn{stop: stop}
		e.mu.Lock()
		e.running[ec.TaskID] = t
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			delete(e.running, ec.TaskID)
			e.mu.Unlock()
		}()
		state, parts, stopped, err := e.send(turnCtx, session, msg, ec, t, yield)
		switch {
		case stopped:
			return
		case turnCtx.Err() != nil && ctx.Err() == nil:
			return // canceled: Cancel has reported it
		case err != nil:
			yield(finish(ec, a2a.TaskStateFailed, []*a2a.Part{a2a.NewTextPart("harness failed: " + err.Error())}), nil)
		case state == a2a.TaskStateCompleted && len(parts) == 0:
			yield(finish(ec, a2a.TaskStateFailed, []*a2a.Part{a2a.NewTextPart("the harness answered with no content")}), nil)
		default:
			yield(finish(ec, state, parts), nil)
		}
	}
}

// send streams the turn to the harness and relays its steps. A turn the harness never took (the
// connection refused, or reset while the request was written, because the process died, as a
// harness restored from kagent's snapshot can the moment it resumes) goes once more to the
// harness the supervisor started in its place. It returns the state the harness ended the turn
// in and its answer; stopped means kagent stopped reading.
func (e *executor) send(ctx context.Context, session string, msg *a2a.Message, ec *a2asrv.ExecutorContext, t *turn,
	yield func(a2a.Event, error) bool) (a2a.TaskState, []*a2a.Part, bool, error) {
	var gen uint64
	if e.sup != nil {
		var err error
		if gen, err = e.sup.awaitReady(ctx); err != nil {
			return "", nil, false, err
		}
	}
	state, parts, took, stopped, err := e.relay(ctx, session, msg, ec, t, yield)
	if err == nil || took || e.sup == nil || !untaken(err) {
		return state, parts, stopped, err
	}
	wait, cancel := context.WithTimeout(ctx, e.sup.readyTimeout)
	defer cancel()
	if _, werr := e.sup.awaitNewer(wait, gen); werr != nil {
		return "", nil, false, fmt.Errorf("%w (and no harness replaced it: %v)", err, werr)
	}
	state, parts, _, stopped, err = e.relay(ctx, session, msg, ec, t, yield)
	return state, parts, stopped, err
}

// harnessParams are the service params of every call to the harness. The transport speaks A2A
// 1.0's JSON-RPC methods, so it says so: from a2a-go 2.7 a server reads a missing A2A-Version as
// 0.3 and refuses it with VersionNotSupported.
func harnessParams(session string) a2aclient.ServiceParams {
	return a2aclient.ServiceParams{sessionHeader: {session}, a2a.SvcParamVersion: {string(a2a.Version)}}
}

// relay is one streamed attempt: took reports whether the harness answered at all.
func (e *executor) relay(ctx context.Context, session string, msg *a2a.Message, ec *a2asrv.ExecutorContext, t *turn,
	yield func(a2a.Event, error) bool) (state a2a.TaskState, parts []*a2a.Part, took, stopped bool, err error) {
	params := harnessParams(session)
	var answer []*a2a.Part
	for ev, serr := range e.harness.SendStreamingMessage(ctx, params, &a2a.SendMessageRequest{Message: msg}) {
		if serr != nil {
			return "", nil, took, false, serr
		}
		took = true
		switch v := ev.(type) {
		case *a2a.Message:
			return a2a.TaskStateCompleted, v.Parts, true, false, nil
		case *a2a.Task:
			e.mu.Lock()
			t.harnessTask = v.ID
			e.mu.Unlock()
			if v.Status.State.Terminal() {
				return v.Status.State, answerParts(v), true, false, nil
			}
		case *a2a.TaskArtifactUpdateEvent:
			if v.Artifact != nil {
				if !v.Append {
					answer = nil
				}
				answer = append(answer, v.Artifact.Parts...)
			}
		case *a2a.TaskStatusUpdateEvent:
			if v.Status.State.Terminal() {
				final := answer
				if v.Status.Message != nil && len(v.Status.Message.Parts) > 0 {
					final = v.Status.Message.Parts
				}
				return v.Status.State, final, true, false, nil
			}
			if v.Status.Message != nil && len(v.Status.Message.Parts) > 0 {
				step := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, v.Status.Message.Parts...)
				step.Metadata = v.Status.Message.Metadata
				su := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, step)
				su.Metadata = v.Metadata
				if !yield(su, nil) {
					return "", nil, true, true, nil
				}
			}
		}
	}
	if !took {
		return "", nil, false, false, errors.New("the harness closed the stream without answering")
	}
	return a2a.TaskStateCompleted, answer, true, false, nil
}

// untaken reports whether err means the turn never reached a live harness: the connection failed
// while dialing or while writing the request. A failure reading the answer is a turn the harness
// took and may have acted on (called tools), which is not sent again.
func untaken(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "write")
}

// Cancel cancels the harness's own task (so it stops its CLI) and the turn, and reports the task
// canceled.
func (e *executor) Cancel(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.mu.Lock()
		t := e.running[ec.TaskID]
		var harnessTask a2a.TaskID
		if t != nil {
			harnessTask = t.harnessTask
		}
		e.mu.Unlock()
		if harnessTask != "" {
			params := harnessParams(ec.ContextID)
			if _, err := e.harness.CancelTask(ctx, params, &a2a.CancelTaskRequest{ID: harnessTask}); err != nil {
				log.Printf("arc-kagent-bridge: cancelling harness task %s: %v", harnessTask, err)
			}
		}
		if t != nil {
			t.stop()
		}
		yield(finish(ec, a2a.TaskStateCanceled, nil), nil)
	}
}

// finish is the task's final status update, carrying the agent's message in kagent's ids.
func finish(ec *a2asrv.ExecutorContext, state a2a.TaskState, parts []*a2a.Part) a2a.Event {
	var msg *a2a.Message
	if len(parts) > 0 {
		msg = a2a.NewMessage(a2a.MessageRoleAgent, parts...)
		msg.ContextID, msg.TaskID = ec.ContextID, ec.TaskID
	}
	return a2a.NewStatusUpdateEvent(ec, state, msg)
}

// answerParts is what the harness answered: a message's parts, or a task's artifacts and final
// status message.
func answerParts(result a2a.SendMessageResult) []*a2a.Part {
	switch r := result.(type) {
	case *a2a.Message:
		return r.Parts
	case *a2a.Task:
		var parts []*a2a.Part
		for _, art := range r.Artifacts {
			parts = append(parts, art.Parts...)
		}
		if len(parts) == 0 && r.Status.Message != nil {
			parts = r.Status.Message.Parts
		}
		return parts
	}
	return nil
}

// text is a parts list's text, for logs and tests.
func text(parts []*a2a.Part) string {
	var b strings.Builder
	for _, p := range parts {
		if t, ok := p.Content.(a2a.Text); ok {
			b.WriteString(string(t))
		}
	}
	return b.String()
}
