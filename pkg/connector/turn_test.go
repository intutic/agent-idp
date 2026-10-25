/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package connector

import (
	"context"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// step is a working status update carrying one step, as a harness on the contract reports it.
func step(ec *a2asrv.ExecutorContext, seq int, kind, text string) a2a.Event {
	meta := map[string]any{"agentidp.seq": seq, "agentidp.event": kind}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart(text),
		a2a.NewDataPart(map[string]any{"agentidp.event": map[string]any{"kind": kind, "text": text, "data": map[string]any{}}}))
	msg.Metadata = meta
	su := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, msg)
	su.Metadata = meta
	return su
}

// agent serves an a2asrv agent whose turns run exec, behind a check that every call carries
// the bearer in token.
func agent(t *testing.T, token string, exec func(ctx context.Context, ec *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool)) (string, *atomic.Int32) {
	t.Helper()
	unauthorized := &atomic.Int32{}
	h := a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(a2asrv.AgentExecutorFunc(
		func(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
					return
				}
				exec(ctx, ec, yield)
			}
		})))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			unauthorized.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/", unauthorized
}

func tokenFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTurnFollowsStepsAndAnswer(t *testing.T) {
	url, unauthorized := agent(t, "gw-token", func(_ context.Context, ec *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		if ec.Message.ContextID != "ctx-1" {
			yield(nil, a2a.ErrInvalidParams)
			return
		}
		time.Sleep(100 * time.Millisecond) // let the follower subscribe before the steps
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, nil), nil)
		yield(step(ec, 1, "tool-use", "run_tests"), nil)
		ae := a2a.NewArtifactUpdateEvent(ec, "reply", a2a.NewTextPart("The build "))
		ae.Append = false
		yield(ae, nil)
		yield(a2a.NewArtifactUpdateEvent(ec, "reply", a2a.NewTextPart("is fixed.")), nil)
		yield(step(ec, 2, "tool-result", "ok"), nil)
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, nil), nil)
	})
	turns := &Turns{TokenFile: tokenFile(t, "gw-token"), RetryWait: 10 * time.Millisecond}
	ctx := context.Background()
	turn, err := turns.Start(ctx, url, "ctx-1", "fix the build", nil)
	if err != nil {
		t.Fatal(err)
	}
	var steps []Step
	var text strings.Builder
	res, err := turn.Follow(ctx, func(s Step) { steps = append(steps, s) }, func(s string) { text.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}
	if res.State != a2a.TaskStateCompleted || res.Reply != "The build is fixed." {
		t.Errorf("result = %+v", res)
	}
	if text.String() != "The build is fixed." {
		t.Errorf("text = %q", text.String())
	}
	if len(steps) != 2 || steps[0] != (Step{Seq: 1, Kind: "tool-use", Text: "run_tests"}) || steps[1].Kind != "tool-result" {
		t.Errorf("steps = %+v", steps)
	}
	if n := unauthorized.Load(); n != 0 {
		t.Errorf("%d calls went without the gateway token", n)
	}
}

func TestFollowerReportsEachStepAndTextOnce(t *testing.T) {
	var steps []int
	var text strings.Builder
	f := &follower{onStep: func(s Step) { steps = append(steps, s.Seq) }, onText: func(s string) { text.WriteString(s) }}
	msg := func(seq int, kind string) *a2a.Message {
		m := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(kind))
		m.Metadata = map[string]any{"agentidp.seq": float64(seq), "agentidp.event": kind}
		return m
	}
	// A live stream, then a resubscription that replays the task as it stands: its history and
	// its answer so far.
	f.step(msg(1, "thinking"))
	f.text("Hel")
	f.step(msg(2, "tool-use"))
	f.step(msg(1, "thinking"))
	f.step(msg(2, "tool-use"))
	f.text("Hello")
	f.step(msg(3, "text")) // answer text is not a step
	f.step(msg(4, "tool-result"))
	if len(steps) != 3 || steps[0] != 1 || steps[1] != 2 || steps[2] != 4 {
		t.Errorf("steps = %v", steps)
	}
	if text.String() != "Hello" {
		t.Errorf("text = %q", text.String())
	}
}

func TestTurnCancel(t *testing.T) {
	started := make(chan struct{})
	url, _ := agent(t, "gw-token", func(ctx context.Context, ec *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, nil), nil)
		close(started)
		<-ctx.Done()
	})
	turns := &Turns{TokenFile: tokenFile(t, "gw-token"), RetryWait: 10 * time.Millisecond}
	ctx := context.Background()
	turn, err := turns.Start(ctx, url, "ctx-2", "wait", nil)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := turn.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := turn.Follow(ctx, func(Step) {}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != a2a.TaskStateCanceled {
		t.Errorf("state = %s, want canceled", res.State)
	}
	if err := turn.Cancel(ctx); err != nil {
		t.Errorf("cancelling a turn that ended: %v", err)
	}
}

func TestTurnWithoutToken(t *testing.T) {
	url, unauthorized := agent(t, "gw-token", func(context.Context, *a2asrv.ExecutorContext, func(a2a.Event, error) bool) {})
	turns := &Turns{TokenFile: tokenFile(t, "wrong")}
	if _, err := turns.Start(context.Background(), url, "ctx-3", "hi", nil); err == nil {
		t.Error("a turn started with the wrong gateway token")
	}
	if unauthorized.Load() == 0 {
		t.Error("the agent saw no unauthorized call")
	}
}

func TestAnApprovalWaitIsNoEnd(t *testing.T) {
	f := &follower{onStep: func(Step) {}, onText: func(string) {}}
	waiting := a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: &a2a.Message{
		Parts: a2a.ContentParts{a2a.NewTextPart("waiting for approval ns/ar-1")}, Metadata: map[string]any{"agentidp.approval": map[string]any{"name": "ar-1"}}}}
	if _, done := f.end(waiting); done {
		t.Error("a task waiting for its approver ended the turn")
	}
	asking := a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: &a2a.Message{Parts: a2a.ContentParts{a2a.NewTextPart("which branch?")}}}
	if r, done := f.end(asking); !done || r.Message != "which branch?" {
		t.Errorf("a task asking its caller: %+v %v", r, done)
	}
}
