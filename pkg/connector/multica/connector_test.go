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

package multica

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/intutic/agent-idp/pkg/connector"
)

// call is one request the fake server got.
type call struct {
	Method, Path, Auth string
	Body               map[string]any
}

// fakeServer answers the daemon API the way docs/ecosystem/multica-runtime-protocol.md records
// it, hands out the tasks it is given once each, and records every call.
type fakeServer struct {
	mu        sync.Mutex
	calls     []call
	tasks     []Task
	cancelled map[string]bool
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch p := r.URL.Path; {
	case p == "/api/daemon/register":
		specs := body["runtimes"].([]any)
		rts := make([]any, 0, len(specs))
		for i, rt := range specs {
			rts = append(rts, map[string]any{"id": "rt-" + string(rune('a'+i)), "name": rt.(map[string]any)["name"]})
		}
		reply(map[string]any{"runtimes": rts})
	case p == "/api/daemon/heartbeat":
		reply(map[string]any{"status": "ok"})
	case p == "/api/daemon/tasks/claim":
		tasks := f.tasks
		f.tasks = nil
		reply(map[string]any{"tasks": tasks})
	case strings.HasPrefix(p, "/api/issues/"):
		if r.Header.Get("Authorization") != "Bearer mat_task" {
			w.WriteHeader(http.StatusUnauthorized)
			reply(map[string]any{"error": "unauthorized"})
			return
		}
		reply(map[string]any{"identifier": "OBS-1", "title": "Fix the build", "description": "It fails on main."})
	case strings.HasSuffix(p, "/status"):
		id := strings.Split(p, "/")[4]
		st := "running"
		if f.cancelled[id] {
			st = "cancelled"
		}
		reply(map[string]any{"status": st})
	case strings.HasSuffix(p, "/session"):
		w.WriteHeader(http.StatusNoContent)
	default:
		reply(map[string]any{"status": "ok"})
	}
}

func (f *fakeServer) callsTo(suffix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if strings.HasSuffix(c.Path, suffix) {
			out = append(out, c)
		}
	}
	return out
}

// fakeTurn reports its steps and text, then ends with res, or waits for a cancel when hold.
type fakeTurn struct {
	steps    []connector.Step
	text     []string
	res      connector.Result
	hold     bool
	canceled chan struct{}
	once     sync.Once
}

func (t *fakeTurn) Follow(ctx context.Context, onStep func(connector.Step), onText func(string)) (connector.Result, error) {
	for _, s := range t.steps {
		onStep(s)
	}
	for _, s := range t.text {
		onText(s)
	}
	if t.hold {
		select {
		case <-ctx.Done():
			return connector.Result{}, ctx.Err()
		case <-t.canceled:
			return connector.Result{State: a2a.TaskStateCanceled}, nil
		}
	}
	return t.res, nil
}

func (t *fakeTurn) Cancel(context.Context) error {
	t.once.Do(func() { close(t.canceled) })
	return nil
}

type fakeTurns struct {
	mu   sync.Mutex
	turn *fakeTurn
	// blockStart makes Start wait for its context, as a send to a cold sandbox waits.
	blockStart bool
	prompts    []string
	ctxIDs     []string
	data       []map[string]any
}

func (f *fakeTurns) Start(ctx context.Context, _, contextID, text string, data map[string]any) (Turn, error) {
	if f.blockStart {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, text)
	f.ctxIDs = append(f.ctxIDs, contextID)
	f.data = append(f.data, data)
	return f.turn, nil
}

type fakeReporter struct {
	mu         sync.Mutex
	registered []RegisteredRuntime
	active     []int
}

func (r *fakeReporter) Registered(_ context.Context, rts []RegisteredRuntime, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.registered = rts
	}
}
func (r *fakeReporter) Heartbeat(context.Context) {}
func (r *fakeReporter) Active(_ context.Context, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active = append(r.active, n)
}

type harness struct {
	srv     *fakeServer
	turns   *fakeTurns
	out     *fakeReporter
	c       *Connector
	tokens  [2]int64 // the session's in/out tokens the fake usage answers
	tokenMu sync.Mutex
}

func newHarness(t *testing.T, turn *fakeTurn) *harness {
	t.Helper()
	h := &harness{srv: &fakeServer{cancelled: map[string]bool{}}, turns: &fakeTurns{turn: turn}, out: &fakeReporter{}}
	ts := httptest.NewServer(h.srv)
	t.Cleanup(ts.Close)
	h.srv.tasks = []Task{{ID: "task-1", RuntimeID: "rt-a", WorkspaceID: "ws", IssueID: "issue-1", IssueIdentifier: "OBS-1",
		ThreadName: "Fix the build", Agent: Agent{Name: "probe", Instructions: "Be brief."}, AuthToken: "mat_task",
		DispatchedAt: "2026-10-24T17:53:42.824084Z"}}
	h.c = &Connector{
		API: &Client{BaseURL: ts.URL, Token: "mul_daemon", HTTP: ts.Client()}, Turns: h.turns, Out: h.out,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Usage: func(context.Context, string, string) (int64, int64, error) {
			h.tokenMu.Lock()
			defer h.tokenMu.Unlock()
			return h.tokens[0], h.tokens[1], nil
		},
		DaemonID: "daemon-1", WorkspaceID: "ws", DeviceName: "test",
		Runtimes:    []Runtime{{Name: "Agent-IDP", Agent: "coder", Endpoint: "http://gateway/a2a/ns/coder/", Model: "m"}},
		Concurrency: 2,
		Poll:        20 * time.Millisecond, Heartbeat: 20 * time.Millisecond, Status: 20 * time.Millisecond,
		Flush: 10 * time.Millisecond, UsageSettle: 40 * time.Millisecond, UsageWait: 2 * time.Second, Grace: time.Second,
	}
	return h
}

func (h *harness) setTokens(in, out int64) {
	h.tokenMu.Lock()
	h.tokens = [2]int64{in, out}
	h.tokenMu.Unlock()
}

func (h *harness) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.c.Run(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// completedRun runs one task that completes, through its usage report.
func completedRun(t *testing.T) *harness {
	t.Helper()
	turn := &fakeTurn{
		steps: []connector.Step{{Seq: 1, Kind: "tool-use", Text: "run_tests"}, {Seq: 2, Kind: "tool-result", Text: "ok"}},
		text:  []string{"The build ", "is fixed."},
		res:   connector.Result{State: a2a.TaskStateCompleted, Reply: "The build is fixed."},
	}
	h := newHarness(t, turn)
	stop := h.run(t)
	eventually(t, "complete", func() bool { return len(h.srv.callsTo("/complete")) == 1 })
	h.setTokens(120, 30)
	eventually(t, "usage", func() bool { return len(h.srv.callsTo("/usage")) == 1 })
	stop()
	return h
}

func TestTaskCompletesRegistersAndStarts(t *testing.T) {
	h := completedRun(t)
	reg := h.srv.callsTo("/api/daemon/register")[0]
	if reg.Auth != "Bearer mul_daemon" || reg.Body["daemon_id"] != "daemon-1" || reg.Body["workspace_id"] != "ws" {
		t.Errorf("register = %+v", reg)
	}
	rt := reg.Body["runtimes"].([]any)[0].(map[string]any)
	if rt["name"] != "Agent-IDP" || rt["type"] != RuntimeType || rt["status"] != "online" {
		t.Errorf("registered runtime = %v", rt)
	}
	if st := h.srv.callsTo("/start"); len(st) != 1 || st[0].Body["dispatched_at"] != "2026-10-24T17:53:42.824084Z" {
		t.Errorf("start = %+v, want the claim's dispatched_at echoed", st)
	}
	if got := h.srv.callsTo("/api/issues/issue-1"); len(got) != 1 || got[0].Auth != "Bearer mat_task" {
		t.Errorf("issue read = %+v, want one with the task's token", got)
	}
	if h.turns.ctxIDs[0] != "multica-issue-1" {
		t.Errorf("contextId = %q", h.turns.ctxIDs[0])
	}
	if p := h.turns.prompts[0]; !strings.HasPrefix(p, "Be brief.\n\nIssue OBS-1: Fix the build\n") || !strings.Contains(p, "It fails on main.") {
		t.Errorf("prompt = %q", p)
	}
	if s := h.srv.callsTo("/session"); len(s) != 1 || s[0].Body["session_id"] != "multica-issue-1" {
		t.Errorf("session = %+v", s)
	}
	if len(h.out.registered) != 1 || h.out.registered[0].ID != "rt-a" {
		t.Errorf("reported registration = %+v", h.out.registered)
	}
	if a := h.out.active; len(a) < 2 || a[0] != 1 || a[len(a)-1] != 0 {
		t.Errorf("reported active tasks = %v", a)
	}
}

func TestTaskCompletesReportsTheTurn(t *testing.T) {
	h := completedRun(t)
	prog := h.srv.callsTo("/progress")
	if len(prog) != 2 || prog[0].Body["summary"] != "Calling: run_tests" || prog[1].Body["step"] != float64(2) {
		t.Errorf("progress = %+v", prog)
	}
	var text string
	for i, m := range h.srv.callsTo("/messages") {
		msg := m.Body["messages"].([]any)[0].(map[string]any)
		if msg["seq"] != float64(i+1) || msg["type"] != "text" {
			t.Errorf("message %d = %v", i, msg)
		}
		text += msg["content"].(string)
	}
	if text != "The build is fixed." {
		t.Errorf("messages carried %q", text)
	}
	if c := h.srv.callsTo("/complete")[0]; c.Body["output"] != "The build is fixed." || c.Body["workspace_id"] != "ws" {
		t.Errorf("complete = %+v", c.Body)
	}
	u := h.srv.callsTo("/usage")[0].Body["usage"].([]any)[0].(map[string]any)
	if u["provider"] != RuntimeType || u["model"] != "m" || u["input_tokens"] != float64(120) || u["output_tokens"] != float64(30) {
		t.Errorf("usage = %v", u)
	}
	if len(h.srv.callsTo("/fail")) != 0 || len(h.srv.callsTo("/cancel-ack")) != 0 {
		t.Error("a completed task was also failed or cancel-acked")
	}
}

func TestTaskCancelledAtMultica(t *testing.T) {
	turn := &fakeTurn{hold: true, canceled: make(chan struct{})}
	h := newHarness(t, turn)
	stop := h.run(t)
	defer stop()
	eventually(t, "the turn to start", func() bool { return len(h.srv.callsTo("/session")) == 1 })
	h.srv.mu.Lock()
	h.srv.cancelled["task-1"] = true
	h.srv.mu.Unlock()
	eventually(t, "cancel-ack", func() bool { return len(h.srv.callsTo("/cancel-ack")) == 1 })
	select {
	case <-turn.canceled:
	default:
		t.Error("the platform turn was not cancelled")
	}
	if len(h.srv.callsTo("/complete")) != 0 || len(h.srv.callsTo("/fail")) != 0 {
		t.Error("a cancelled task was completed or failed")
	}
}

func TestTaskFails(t *testing.T) {
	turn := &fakeTurn{res: connector.Result{State: a2a.TaskStateFailed, Message: "agent failed: model unreachable"}}
	h := newHarness(t, turn)
	stop := h.run(t)
	defer stop()
	eventually(t, "fail", func() bool { return len(h.srv.callsTo("/fail")) == 1 })
	f := h.srv.callsTo("/fail")[0].Body
	if f["error"] != "agent failed: model unreachable" || f["failure_reason"] != FailureAgentError || f["session_id"] != "multica-issue-1" {
		t.Errorf("fail = %v", f)
	}
}

func TestStoppingFailsRunningTasks(t *testing.T) {
	turn := &fakeTurn{hold: true, canceled: make(chan struct{})}
	h := newHarness(t, turn)
	stop := h.run(t)
	eventually(t, "the turn to start", func() bool { return len(h.srv.callsTo("/session")) == 1 })
	stop()
	if f := h.srv.callsTo("/fail"); len(f) != 1 || !strings.Contains(f[0].Body["error"].(string), "connector stopped") {
		t.Errorf("fail = %+v", f)
	}
	select {
	case <-turn.canceled:
	default:
		t.Error("the platform turn was left running")
	}
}

func TestStoppingReportsUsageAtOnce(t *testing.T) {
	h := newHarness(t, &fakeTurn{res: connector.Result{State: a2a.TaskStateCompleted, Reply: "done"}})
	h.c.UsageSettle, h.c.UsageWait, h.c.Grace = time.Hour, time.Hour, 5*time.Second
	stop := h.run(t)
	eventually(t, "complete", func() bool { return len(h.srv.callsTo("/complete")) == 1 })
	h.setTokens(50, 5)
	start := time.Now()
	stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stopping took %s: the usage report waited for its settle time", d)
	}
	if u := h.srv.callsTo("/usage"); len(u) != 1 {
		t.Errorf("usage reports = %d, want the one the metering had", len(u))
	}
}

func TestStoppingWhileTheSendWaits(t *testing.T) {
	h := newHarness(t, &fakeTurn{})
	h.turns.blockStart = true
	stop := h.run(t)
	eventually(t, "the send to start", func() bool { return len(h.srv.callsTo("/session")) == 1 })
	stop()
	if f := h.srv.callsTo("/fail"); len(f) != 1 || f[0].Body["error"] != stoppedMessage {
		t.Errorf("fail = %+v, want the connector-stopped reason", f)
	}
}

func TestPromptFallsBackToTheTask(t *testing.T) {
	got := Prompt(&Task{IssueIdentifier: "OBS-9", ThreadName: "Title"}, &Issue{})
	if got != "Issue OBS-9: Title\n" {
		t.Errorf("Prompt = %q", got)
	}
}

func TestSummaryClips(t *testing.T) {
	s := summary(connector.Step{Kind: "thinking", Text: strings.Repeat("a ", 300)})
	if !strings.HasPrefix(s, "Thinking: a a") || len(s) > len("Thinking: ")+summaryLimit+len("…") {
		t.Errorf("summary = %q (%d)", s, len(s))
	}
}
