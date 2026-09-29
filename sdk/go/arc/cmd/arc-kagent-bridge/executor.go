package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// executor runs each turn kagent hands the runtime on the harness child: it reports the task
// submitted, sends the message to the harness over A2A v1.0 JSON-RPC (in the instance's own
// context, with the session header the harness forwards on its model calls), and completes the
// task with the harness's answer — every event in the task and context kagent assigned, which it
// rejects any other of. kagent's app wraps it with the task store it writes each task to.
type executor struct {
	harness a2aclient.Transport
	keys    *bearers
	// sup, when set, holds a turn until the harness is ready, and sends it again to the harness
	// that replaced one that died under it (supervisor.go).
	sup *supervisor
}

func newExecutor(harnessURL string, keys *bearers) *executor {
	return &executor{harness: a2aclient.NewJSONRPCTransport(harnessURL, &http.Client{}), keys: keys}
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
		result, err := e.send(ctx, session, msg)
		if err != nil {
			yield(finish(ec, a2a.TaskStateFailed, []*a2a.Part{a2a.NewTextPart("harness failed: " + err.Error())}), nil)
			return
		}
		parts := answerParts(result)
		if len(parts) == 0 {
			yield(finish(ec, a2a.TaskStateFailed, []*a2a.Part{a2a.NewTextPart("the harness answered with no content")}), nil)
			return
		}
		yield(finish(ec, a2a.TaskStateCompleted, parts), nil)
	}
}

// send sends the turn to the harness. A turn the harness never took (the connection refused, or
// reset while the request was written, because the process died, as a harness restored from
// kagent's snapshot can the moment it resumes) goes once more to the harness the supervisor
// started in its place.
func (e *executor) send(ctx context.Context, session string, msg *a2a.Message) (a2a.SendMessageResult, error) {
	var gen uint64
	if e.sup != nil {
		var err error
		if gen, err = e.sup.awaitReady(ctx); err != nil {
			return nil, err
		}
	}
	params := a2aclient.ServiceParams{sessionHeader: {session}}
	result, err := e.harness.SendMessage(ctx, params, &a2a.SendMessageRequest{Message: msg})
	if err == nil || e.sup == nil || !untaken(err) {
		return result, err
	}
	wait, cancel := context.WithTimeout(ctx, e.sup.readyTimeout)
	defer cancel()
	if _, werr := e.sup.awaitNewer(wait, gen); werr != nil {
		return nil, fmt.Errorf("%w (and no harness replaced it: %v)", err, werr)
	}
	return e.harness.SendMessage(ctx, params, &a2a.SendMessageRequest{Message: msg})
}

// untaken reports whether err means the turn never reached a live harness: the connection failed
// while dialing or while writing the request. A failure reading the answer is a turn the harness
// took and may have acted on (called tools), which is not sent again.
func untaken(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "write")
}

// Cancel reports the task canceled; the harness's own turn, if still running, ends when its
// request context does.
func (e *executor) Cancel(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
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
