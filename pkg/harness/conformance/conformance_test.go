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

package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	grpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"google.golang.org/grpc"
)

// fakeAgent serves the contract; the flags break one rule each.
type fakeAgent struct {
	noCardURL, taskResult, badUnknownCode, v1Card      bool
	noV1, noV03, v1StreamUnended, v1StreamEndsWithTask bool
	noTasks                                            bool
	// oneTurn answers its first task and fails every later one, as a harness whose agent process
	// dies after a turn does (ARC-14b).
	oneTurn           bool
	sends             atomic.Int32
	cardURL, grpcAddr string
}

// serveTasks answers ARC-14/17 like the shim: a send that asks not to wait answers task "t",
// already completed; tasks/get, GetTask and a resubscribe answer for it. False when the request
// is not a task call.
func (f *fakeAgent) serveTasks(w http.ResponseWriter, id any, method string, params map[string]any) bool {
	cfg, _ := params["configuration"].(map[string]any)
	nonBlocking := cfg["blocking"] == false || cfg["returnImmediately"] == true
	v1 := !strings.Contains(method, "/")
	text := []any{map[string]any{"kind": "text", "text": "hello"}}
	state := "completed"
	if v1 {
		text, state = []any{map[string]any{"text": "hello"}}, "TASK_STATE_COMPLETED"
	}
	task := map[string]any{"id": "t", "contextId": "c", "status": map[string]any{"state": state},
		"artifacts": []any{map[string]any{"artifactId": "a", "parts": text}}}
	if !v1 {
		task["kind"] = "task"
	}
	reply := func(result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	failedTask := func(taskID string) map[string]any {
		failed := map[string]any{"id": taskID, "contextId": "c", "status": map[string]any{"state": "failed"}}
		if v1 {
			failed["status"] = map[string]any{"state": "TASK_STATE_FAILED"}
		} else {
			failed["kind"] = "task"
		}
		return failed
	}
	switch {
	case f.oneTurn && (method == "message/send" || method == "SendMessage") && nonBlocking && f.sends.Add(1) > 1:
		if v1 {
			reply(map[string]any{"task": failedTask("t2")})
		} else {
			reply(failedTask("t2"))
		}
	case f.oneTurn && (method == "tasks/get" || method == "GetTask") && params["id"] == "t2":
		reply(failedTask("t2"))
	case (method == "message/send" || method == "SendMessage") && nonBlocking:
		if v1 {
			reply(map[string]any{"task": task})
		} else {
			reply(task)
		}
	case method == "tasks/get" || method == "GetTask":
		reply(task)
	case method == "tasks/resubscribe" || method == "SubscribeToTask":
		w.Header().Set("Content-Type", "text/event-stream")
		first, last := any(task), any(map[string]any{"kind": "status-update", "taskId": "t", "final": true, "status": map[string]any{"state": state}})
		if v1 {
			first, last = map[string]any{"task": task}, map[string]any{"statusUpdate": map[string]any{"taskId": "t", "status": map[string]any{"state": state}}}
		}
		for _, ev := range []any{first, last} {
			frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": ev})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
		}
	default:
		return false
	}
	return true
}

func (f *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/.well-known/agent-card.json") {
		card := map[string]any{"name": "fake", "description": "d", "version": "1", "skills": []any{},
			"protocolVersion": "0.3.0", "defaultInputModes": []any{"text/plain"}, "defaultOutputModes": []any{"text/plain"}}
		switch {
		case f.v1Card:
			delete(card, "protocolVersion")
			card["supportedInterfaces"] = []any{map[string]any{"url": f.cardURL, "protocolBinding": "JSONRPC", "protocolVersion": "1.0"}}
		case !f.noCardURL:
			card["url"] = f.cardURL
		}
		card["capabilities"] = map[string]any{"streaming": true}
		if f.grpcAddr != "" {
			card["supportedInterfaces"] = []any{map[string]any{"url": f.grpcAddr, "protocolBinding": "GRPC", "protocolVersion": "1.0"}}
		}
		_ = json.NewEncoder(w).Encode(card)
		return
	}
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	if f.noV03 && strings.Contains(req.Method, "/") {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "v1.0 only"}})
		return
	}
	if !f.noTasks && f.serveTasks(w, req.ID, req.Method, req.Params) {
		return
	}
	if req.Method == "message/stream" {
		// ARC-9: the smallest conformant stream — a submitted Task, the reply as an artifact,
		// a final completed status — as JSON-RPC responses over SSE.
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []map[string]any{
			{"kind": "task", "id": "t", "status": map[string]any{"state": "submitted"}},
			{"kind": "artifact-update", "taskId": "t", "artifact": map[string]any{"parts": []any{map[string]any{"kind": "text", "text": "hello"}}}},
			{"kind": "status-update", "taskId": "t", "final": true, "status": map[string]any{"state": "completed"}},
		} {
			frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": ev})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
		}
		return
	}
	if !f.noV1 && (req.Method == "SendMessage" || req.Method == "SendStreamingMessage") {
		f.serveV1(w, req.ID, req.Method)
		return
	}
	if req.Method != "message/send" {
		code := -32601
		if f.badUnknownCode {
			code = -32000
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": "nope"}})
		return
	}
	agentText := []any{map[string]any{"kind": "text", "text": "hello"}}
	result := map[string]any{"kind": "message", "role": "agent", "messageId": "m", "parts": agentText}
	if f.taskResult {
		result = map[string]any{"kind": "task", "id": "t", "artifacts": []any{map[string]any{"parts": agentText}}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

// serveV1 answers the A2A v1.0 methods: SendMessage with a message (or a task), and
// SendStreamingMessage with a working status, the reply as an artifact and a completed status.
func (f *fakeAgent) serveV1(w http.ResponseWriter, id any, method string) {
	text := []any{map[string]any{"text": "hello"}}
	if method == "SendMessage" {
		result := map[string]any{"message": map[string]any{"role": "ROLE_AGENT", "messageId": "m", "parts": text}}
		if f.taskResult {
			result = map[string]any{"task": map[string]any{"id": "t", "status": map[string]any{"state": "TASK_STATE_COMPLETED"},
				"artifacts": []any{map[string]any{"artifactId": "a", "parts": text}}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		return
	}
	final := "TASK_STATE_COMPLETED"
	if f.v1StreamUnended {
		final = "TASK_STATE_WORKING"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	last := map[string]any{"statusUpdate": map[string]any{"taskId": "t", "contextId": "c", "status": map[string]any{"state": final}}}
	if f.v1StreamEndsWithTask {
		last = map[string]any{"task": map[string]any{"id": "t", "contextId": "c", "status": map[string]any{"state": final}}}
	}
	for _, ev := range []map[string]any{
		{"statusUpdate": map[string]any{"taskId": "t", "contextId": "c", "status": map[string]any{"state": "TASK_STATE_WORKING"}}},
		{"artifactUpdate": map[string]any{"taskId": "t", "contextId": "c", "artifact": map[string]any{"artifactId": "a", "parts": text}}},
		last,
	} {
		frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": ev})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
	}
}

func run(t *testing.T, f *fakeAgent, expectedURL string) Report {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	if f.cardURL == "" {
		f.cardURL = srv.URL + "/"
	}
	return Run(context.Background(), srv.Client(), srv.URL, Options{ExpectedURL: expectedURL})
}

func failed(rep Report) []string {
	var ids []string
	for _, r := range rep.Results {
		if !r.Passed {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

func TestRun(t *testing.T) {
	if rep := run(t, &fakeAgent{}, ""); !rep.Conformant() || len(failed(rep)) != 0 {
		t.Errorf("compliant agent: %s", rep)
	}
	if rep := run(t, &fakeAgent{taskResult: true}, ""); len(failed(rep)) != 0 {
		t.Errorf("task-shaped result must be accepted: %s", rep)
	}

	rep := run(t, &fakeAgent{noTasks: true}, "")
	if rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-14,ARC-14b,ARC-17" {
		t.Errorf("an agent that keeps no tasks: conformant=%v failed=%v", rep.Conformant(), failed(rep))
	}

	rep = run(t, &fakeAgent{oneTurn: true}, "")
	if !rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-14b" {
		t.Errorf("an agent whose second turn fails: conformant=%v (a SHOULD) failed=%v", rep.Conformant(), failed(rep))
	}

	rep = run(t, &fakeAgent{noCardURL: true}, "")
	if rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-3" {
		t.Errorf("card without url: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{cardURL: "http://elsewhere/"}, "http://gateway/a2a/ns/agent/")
	if strings.Join(failed(rep), ",") != "ARC-3" {
		t.Errorf("card url mismatch: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{v1Card: true}, "")
	if len(failed(rep)) != 0 {
		t.Errorf("an A2A v1.0 card (supportedInterfaces) must be accepted: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{badUnknownCode: true}, "")
	if !rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-7" {
		t.Errorf("a SHOULD failure must not break conformance: conformant=%v failed=%v", rep.Conformant(), failed(rep))
	}
	if !strings.Contains(rep.String(), "FAIL ARC-7") || !strings.Contains(rep.String(), "=> CONFORMANT") {
		t.Errorf("report rendering:\n%s", rep)
	}
}

func TestRunV1(t *testing.T) {
	rep := run(t, &fakeAgent{noV1: true}, "")
	if rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-12,ARC-12b" {
		t.Errorf("a v0.3-only agent: conformant=%v failed=%v", rep.Conformant(), failed(rep))
	}
	if rep = run(t, &fakeAgent{v1StreamEndsWithTask: true}, ""); len(failed(rep)) != 0 {
		t.Errorf("a v1.0 stream ending with the terminal task (kagent 1.0's way): failed=%v", failed(rep))
	}
	rep = run(t, &fakeAgent{v1StreamUnended: true}, "")
	if rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-12b" {
		t.Errorf("a v1.0 stream that never ends the turn, on a card that streams: conformant=%v failed=%v", rep.Conformant(), failed(rep))
	}
}

func TestRunOneVersionHarness(t *testing.T) {
	runWith := func(f *fakeAgent, versions []string) Report {
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		f.cardURL = srv.URL + "/"
		return Run(context.Background(), srv.Client(), srv.URL, Options{A2AVersions: versions})
	}
	rep := runWith(&fakeAgent{noV1: true}, []string{"0.3"})
	if !rep.Conformant() || strings.Contains(rep.String(), "ARC-12") || !strings.Contains(rep.String(), "checked in A2A 0.3 only") {
		t.Errorf("a v0.3-only harness declared as such: %s", rep)
	}
	rep = runWith(&fakeAgent{noV03: true}, []string{"1.0"})
	if !rep.Conformant() || strings.Contains(rep.String(), "ARC-5 ") || strings.Contains(rep.String(), "ARC-9 ") {
		t.Errorf("a v1.0-only harness declared as such: %s", rep)
	}
	if rep = runWith(&fakeAgent{noV03: true}, nil); rep.Conformant() {
		t.Errorf("a v1.0-only harness declared as speaking both must fail: %s", rep)
	}
}

func TestRunGRPC(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	grpcv1.NewHandler(a2asrv.NewHandler(a2asrv.AgentExecutorFunc(
		func(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("over grpc")), nil)
			}
		}))).RegisterWith(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	rep := run(t, &fakeAgent{grpcAddr: lis.Addr().String()}, "")
	results := map[string]bool{}
	for _, r := range rep.Results {
		results[r.ID] = r.Passed
	}
	if passed, ran := results["ARC-13"]; !ran || !passed {
		t.Errorf("a card listing a working gRPC interface: %s", rep)
	}
	rep = run(t, &fakeAgent{grpcAddr: "127.0.0.1:1"}, "")
	for _, r := range rep.Results {
		if r.ID == "ARC-13" && r.Passed {
			t.Error("ARC-13 passed against an address nothing listens on")
		}
	}
	if rep = run(t, &fakeAgent{}, ""); strings.Contains(rep.String(), "ARC-13") {
		t.Error("ARC-13 runs only when the card lists a gRPC interface")
	}
}

func TestRun_Unreachable(t *testing.T) {
	rep := Run(context.Background(), http.DefaultClient, "http://127.0.0.1:1/", Options{})
	if rep.Conformant() {
		t.Error("an unreachable endpoint cannot be conformant")
	}
}

// toolHarness is a harness whose model is a log: each message/send "calls the model" by
// recording the session header it was sent (or not), offering tools, and answers as a harness
// that did or did not call its tool.
type toolHarness struct {
	fakeAgent
	forwardSession, callsTool, offersForbidden bool
	log                                        map[string][]string // session -> tools offered on each model call
}

func (h *toolHarness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.fakeAgent.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &req) != nil || req.Method != "message/send" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.fakeAgent.ServeHTTP(w, r)
		return
	}
	session := ""
	if h.forwardSession {
		session = r.Header.Get(SessionHeader)
	}
	offered := []string{"echo"}
	if h.offersForbidden {
		offered = append(offered, "reverse")
	}
	h.log[session] = offered
	text := "hello"
	if h.callsTool {
		text = "mockllm-echo: mock-mcp-echo: tool check"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
		"kind": "message", "role": "agent", "messageId": "m", "parts": []any{map[string]any{"kind": "text", "text": text}}}})
}

func TestRunToolAndSessionChecks(t *testing.T) {
	check := func(h *toolHarness) map[string]bool {
		t.Helper()
		h.log = map[string][]string{}
		harness := httptest.NewServer(h)
		t.Cleanup(harness.Close)
		h.cardURL = harness.URL + "/"
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var calls []map[string]any
			if tools, ok := h.log[r.URL.Query().Get("session")]; ok {
				calls = append(calls, map[string]any{"tools": tools})
			}
			_ = json.NewEncoder(w).Encode(calls)
		}))
		t.Cleanup(model.Close)
		rep := Run(context.Background(), harness.Client(), harness.URL, Options{
			ModelLogURL: model.URL, ToolEcho: "mock-mcp-echo", ForbiddenTools: []string{"reverse"}})
		passed := map[string]bool{}
		for _, r := range rep.Results {
			passed[r.ID] = r.Passed
		}
		return passed
	}

	good := check(&toolHarness{forwardSession: true, callsTool: true})
	if !good["ARC-10"] || !good["ARC-10b"] || !good["ARC-11"] {
		t.Errorf("a harness that forwards the session and calls its tool: %v", good)
	}
	if got := check(&toolHarness{forwardSession: false, callsTool: true}); got["ARC-11"] {
		t.Error("ARC-11 must fail when the model never sees the session header")
	}
	if got := check(&toolHarness{forwardSession: true, callsTool: false}); got["ARC-10"] {
		t.Error("ARC-10 must fail when the reply carries no tool result")
	}
	if got := check(&toolHarness{forwardSession: true, callsTool: true, offersForbidden: true}); got["ARC-10b"] {
		t.Error("ARC-10b must fail when the model is offered a tool TOOL_<NAME>_TOOLS leaves out")
	}
}

func TestCheckToolEcho(t *testing.T) {
	for text, ok := range map[string]bool{
		"mockllm-echo: mock-mcp-echo: hi":                        true,
		"mockllm-echo: [Tool 'echo' executed.]mock-mcp-echo: hi": true,
		"mock-mcp-echo: hi":                                      false, // the raw result, no model answer
		"mockllm-echo: hi":                                       false, // the model answered without the tool
		"mock-mcp-echo: x then mockllm-echo: hi":                 false, // the result is not what the model answered from
	} {
		if err := checkToolEcho(text, "mock-mcp-echo"); (err == nil) != ok {
			t.Errorf("checkToolEcho(%q) = %v, want ok=%v", text, err, ok)
		}
	}
}

// cancelAgent keeps task "t" working until it is cancelled, or ignores cancels when stubborn.
type cancelAgent struct {
	mu       sync.Mutex
	state    string
	stubborn bool
}

func (a *cancelAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	a.mu.Lock()
	defer a.mu.Unlock()
	switch req.Method {
	case "message/send":
		a.state = "working"
	case "tasks/cancel":
		if !a.stubborn {
			a.state = "canceled"
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
		"result": map[string]any{"kind": "task", "id": "t", "status": map[string]any{"state": a.state}}})
}

func TestCheckCancel(t *testing.T) {
	for _, tc := range []struct {
		stubborn bool
		want     string
	}{{false, ""}, {true, "still working"}} {
		srv := httptest.NewServer(&cancelAgent{stubborn: tc.stubborn})
		err := checkCancel(context.Background(), taskProbe{c: srv.Client(), endpoint: srv.URL + "/"}, "mockllm-slow-60")
		srv.Close()
		if tc.want == "" && err != nil {
			t.Errorf("an agent that cancels: %v", err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("an agent that ignores cancel: err = %v, want %q", err, tc.want)
		}
	}
}

// refusalHarness is a harness bound to an echo and a reverse tool, offered to its model under
// its own names, whose reverse calls stop running once a policy refuses them (unless it is the
// broken one that ignores the policy).
type refusalHarness struct {
	fakeAgent
	ignoresPolicy bool
	catalog       bool // its tools offered through Grok Build's catalog (search_tool, use_tool)
	refused       string
	refusedArg    string
	log           map[string][]string
}

func (h *refusalHarness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.fakeAgent.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
		Params struct {
			Message struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil || req.Method != "message/send" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.fakeAgent.ServeHTTP(w, r)
		return
	}
	prompt := req.Params.Message.Parts[0].Text
	h.log[r.Header.Get(SessionHeader)] = []string{"mcp__tools__echo", "mcp__tools__reverse", "Bash"}
	reverseTool := "mcp__tools__reverse"
	if h.catalog {
		h.log[r.Header.Get(SessionHeader)] = []string{"search_tool", "use_tool", "Bash"}
		reverseTool = "use_tool"
	}
	text := "mockllm-echo: mock-mcp-echo: " + prompt
	switch {
	case strings.Contains(prompt, "mockllm-call-reverse"):
		text = "mockllm-echo: " + reversed(prompt)
		if h.refused == reverseTool && (!h.catalog || h.refusedArg == "reverse") && !h.ignoresPolicy {
			text = "[Intutic] Blocked tool call: mcp__tools__reverse."
		}
	case strings.Contains(prompt, "mockllm-call-shell"):
		text = "mockllm-echo: " + shellRan
		if h.refused == "Bash" && !h.ignoresPolicy {
			text = "error: [Intutic Guardrail] HELD: Held for human review: Bash"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
		"kind": "message", "role": "agent", "messageId": "m", "parts": []any{map[string]any{"kind": "text", "text": text}}}})
}

func TestRunRefusedToolCheck(t *testing.T) {
	check := func(h *refusalHarness, atGate, shell bool) (bool, string) {
		t.Helper()
		id := "ARC-22"
		if atGate {
			id = "ARC-23"
		}
		if shell {
			id = "ARC-24"
		}
		h.log = map[string][]string{}
		harness := httptest.NewServer(h)
		t.Cleanup(harness.Close)
		h.cardURL = harness.URL + "/"
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var calls []map[string]any
			if tools, ok := h.log[r.URL.Query().Get("session")]; ok {
				calls = append(calls, map[string]any{"tools": tools})
			}
			_ = json.NewEncoder(w).Encode(calls)
		}))
		t.Cleanup(model.Close)
		rep := Run(context.Background(), harness.Client(), harness.URL, Options{
			ModelLogURL: model.URL, ToolEcho: "mock-mcp-echo", RefusedAtGate: atGate, RefusedShell: shell,
			Refuse: func(_ context.Context, tool, arg string) error { h.refused, h.refusedArg = tool, arg; return nil }})
		for _, r := range rep.Results {
			if r.ID == id {
				return r.Passed, r.Detail
			}
		}
		t.Fatalf("%s did not run", id)
		return false, ""
	}
	for _, mode := range []struct{ atGate, shell bool }{{false, false}, {true, false}, {true, true}} {
		if ok, detail := check(&refusalHarness{}, mode.atGate, mode.shell); !ok {
			t.Errorf("%+v: a harness whose refused call does not run: %s", mode, detail)
		}
		if ok, _ := check(&refusalHarness{ignoresPolicy: true}, mode.atGate, mode.shell); ok {
			t.Errorf("%+v: the check must fail when the refused tool still runs", mode)
		}
	}
	// A harness offering its tools through a catalog: the policy names the catalog's call tool
	// and the reverse tool in its arguments.
	if ok, detail := check(&refusalHarness{catalog: true}, false, false); !ok {
		t.Errorf("a catalog harness whose refused call does not run: %s", detail)
	}
}
