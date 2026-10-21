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

package sessionrouter

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testSession = "my-agent-session-abc123"

func TestTaskIDScoping(t *testing.T) {
	scoped := ScopeTaskID("s1", "task:with:colons")
	if scoped != "agentidp:s1:task:with:colons" || ScopeTaskID("s1", scoped) != scoped || ScopeTaskID("s1", "") != "" {
		t.Errorf("scoping: %q", scoped)
	}
	if s, raw, ok := UnscopeTaskID(scoped); !ok || s != "s1" || raw != "task:with:colons" {
		t.Errorf("unscope = %q %q %v", s, raw, ok)
	}
	for _, bare := range []string{"task-1", "agentidp:", "agentidp:s1", "agentidp::x"} {
		if _, _, ok := UnscopeTaskID(bare); ok {
			t.Errorf("%q is not a scoped id", bare)
		}
	}
}

func TestUnscopeRequest(t *testing.T) {
	got, err := unscopeRequest([]byte(`{"jsonrpc":"2.0","id":12345678901234567890,"method":"GetTask","params":{"id":"agentidp:s1:t-9","historyLength":2}}`), "s1")
	if err != nil || !strings.Contains(string(got), `"id":"t-9"`) || !strings.Contains(string(got), `12345678901234567890`) {
		t.Errorf("GetTask: %s %v (the request id must survive exactly)", got, err)
	}
	got, err = unscopeRequest([]byte(`{"method":"message/send","params":{"message":`+
		`{"taskId":"agentidp:s1:t-1","referenceTaskIds":["agentidp:s1:t-0","bare"]}}}`), "s1")
	if err != nil || !strings.Contains(string(got), `"taskId":"t-1"`) || !strings.Contains(string(got), `["t-0","bare"]`) {
		t.Errorf("send continuing a task: %s %v", got, err)
	}
	var scopeErr errTaskScope
	if _, err := unscopeRequest([]byte(`{"method":"CancelTask","params":{"id":"agentidp:other:t-1"}}`), "s1"); !errors.As(err, &scopeErr) {
		t.Errorf("a task of another session: err = %v", err)
	}
	if got, err := unscopeRequest([]byte(`{not json`), "s1"); err != nil || string(got) != `{not json` {
		t.Errorf("an unparseable body passes through for the upstream to answer: %s %v", got, err)
	}
}

func TestScopeResultFindsEveryTaskID(t *testing.T) {
	for _, tc := range []struct{ method, in, want string }{
		{"message/send", `{"id":1,"result":{"kind":"task","id":"t-1","history":[{"kind":"message","taskId":"t-1"}]}}`, `"id":"agentidp:s:t-1"`},
		{"message/send", `{"id":1,"result":{"kind":"message","taskId":"t-1","referenceTaskIds":["t-0"]}}`, `["agentidp:s:t-0"]`},
		{"SendMessage", `{"id":1,"result":{"task":{"id":"t-1","status":{"state":"TASK_STATE_COMPLETED"}}}}`, `"id":"agentidp:s:t-1"`},
		{"GetTask", `{"id":1,"result":{"id":"t-1","contextId":"c"}}`, `"id":"agentidp:s:t-1"`},
		{"SendStreamingMessage", `{"id":1,"result":{"statusUpdate":{"taskId":"t-1"}}}`, `"taskId":"agentidp:s:t-1"`},
	} {
		got := string(scopeResult([]byte(tc.in), "s", tc.method))
		if !strings.Contains(got, tc.want) || !strings.Contains(got, `"id":1`) {
			t.Errorf("%s %s → %s, want %s (the JSON-RPC id untouched)", tc.method, tc.in, got, tc.want)
		}
		if strings.Contains(got, `"agentidp:s:agentidp:`) {
			t.Errorf("scoped twice: %s", got)
		}
	}
}

func TestScopingWriterStreamsEventsAsTheyCome(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newScopingWriter(rec, "s", "message/stream")
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`data: {"id":1,"result":{"kind":"task","id":"t-1"}}` + "\n\n" + `data: {"id":1,"result":{"kind":"status-up`))
	if first := rec.Body.String(); !strings.Contains(first, `"id":"agentidp:s:t-1"`) || strings.Contains(first, "status-up") {
		t.Errorf("after the first event: %q (a whole line goes out scoped; a partial one waits)", first)
	}
	_, _ = w.Write([]byte(`date","taskId":"t-1","final":true}}` + "\n\n"))
	w.finish()
	if out := rec.Body.String(); strings.Count(out, "agentidp:s:t-1") != 2 || !strings.HasSuffix(out, "\n\n") {
		t.Errorf("stream = %q", out)
	}
}

func TestRouter_ScopesTaskIDsBothWays(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "999") // the router rewrites the body: it must not keep this
		_, _ = fmt.Fprint(w, `{"jsonrpc":"2.0","id":"g","result":{"id":"t-7","contextId":"c","status":{"state":"TASK_STATE_WORKING"}}}`)
	}))
	defer upstream.Close()
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL, Agent: "my-agent"}}}}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":"g","method":"GetTask","params":{"id":"agentidp:`+testSession+`:t-7"}}`))
	if !strings.Contains(gotBody, `"id":"t-7"`) {
		t.Errorf("the sandbox saw %s, want its own task id", gotBody)
	}
	if !strings.Contains(rec.Body.String(), `"id":"agentidp:`+testSession+`:t-7"`) {
		t.Errorf("reply %s, want the task id scoped to the session", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":"x","method":"GetTask","params":{"id":"agentidp:another-session:t-7"}}`))
	if !strings.Contains(rec.Body.String(), `"code":-32001`) {
		t.Errorf("a task of another conversation: %s", rec.Body.String())
	}
}

func TestRouter_TaskCallForAnUnknownSessionIsTaskNotFoundAtOnce(t *testing.T) {
	res := &fakeResolver{targets: []Target{{Reason: "AgentSession team-a/gone not found yet"}}}
	r := &Router{Resolver: res, ReadyTimeout: time.Hour}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"agentidp:`+testSession+`:t-1"}}`))
	if !strings.Contains(rec.Body.String(), `"code":-32001`) || res.calls.Load() != 1 {
		t.Errorf("an unknown session: %s after %d resolves, want task-not-found without waiting", rec.Body.String(), res.calls.Load())
	}
}

func TestRouter_RefusesAnotherAgentsSession(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: "http://unused", Agent: "someone-else"}}}}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"agentidp:`+testSession+`:t-1"}}`))
	if !strings.Contains(rec.Body.String(), `"code":-32001`) {
		t.Errorf("a session of another agent: %s", rec.Body.String())
	}
}

func TestRouter_UnroutedTaskCallIsTaskNotFound(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"t-1"}}`))
	r.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"code":-32001`) {
		t.Errorf("a task call with no session: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{}}`)))
	if !strings.Contains(rec.Body.String(), `"code":-32600`) {
		t.Errorf("a v1.0 send with no session headers: %s", rec.Body.String())
	}
}

func TestBridge_V1SendStreamAndTaskCalls(t *testing.T) {
	svc, addr := startFakeA2A(t)
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", ContextID: "ctx-a", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":1,"method":"SendMessage",`+
		`"params":{"message":{"role":"ROLE_USER","messageId":"m1","contextId":"ctx-a","parts":[{"text":"hello"}]}}}`))
	body := rec.Body.String()
	for _, want := range []string{`"message":{`, `"role":"ROLE_AGENT"`, `"text":"mockllm-echo: hello"`, `"contextId":"ctx-a"`} {
		if !strings.Contains(body, want) {
			t.Errorf("SendMessage reply lacks %s: %s", want, body)
		}
	}
	if svc.lastMsg.GetContextId() != "inst-1" || svc.lastMsg.GetMessageId() != "m1" {
		t.Errorf("forwarded %+v: the message must carry the kagent Session's id as its contextId", svc.lastMsg)
	}

	svc.answerWithTask = true
	rec = httptest.NewRecorder()
	req := grpcRequest(`{"jsonrpc":"2.0","id":2,"method":"SendStreamingMessage",` +
		`"params":{"message":{"role":"ROLE_USER","messageId":"m2","parts":[{"text":"hi"}]}}}`)
	req.Header.Set("Accept", "text/event-stream")
	r.ServeHTTP(rec, req)
	events := strings.Count(rec.Body.String(), "data: ")
	if events != 4 || !strings.Contains(rec.Body.String(), `"statusUpdate"`) || !strings.Contains(rec.Body.String(), `"artifactUpdate"`) ||
		!strings.Contains(rec.Body.String(), `"taskId":"agentidp:`+testSession+`:task-1"`) || !strings.Contains(rec.Body.String(), "TASK_STATE_COMPLETED") {
		t.Errorf("SendStreamingMessage relayed %d events: %s", events, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":3,"method":"GetTask","params":{"id":"agentidp:`+testSession+`:task-1"}}`))
	for _, want := range []string{`"result":{`, `"id":"agentidp:` + testSession + `:task-1"`, `"contextId":"ctx-a"`, `"ROLE_AGENT"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GetTask reply lacks %s: %s", want, rec.Body.String())
		}
	}
	if strings.Contains(rec.Body.String(), `"task":{`) {
		t.Errorf("GetTask's result is the bare Task: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":4,"method":"tasks/get","params":{"id":"agentidp:`+testSession+`:task-1"}}`))
	if b := rec.Body.String(); !strings.Contains(b, `"kind":"task"`) || !strings.Contains(b, `"state":"completed"`) || !strings.Contains(b, `mockllm-echo: hi`) {
		t.Errorf("v0.3 tasks/get: %s", b)
	}
}

func TestBridge_UnknownTaskIsTaskNotFound(t *testing.T) {
	svc, addr := startFakeA2A(t)
	svc.unknownTasks = true
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"agentidp:`+testSession+`:nope"}}`))
	if !strings.Contains(rec.Body.String(), `"code":-32001`) {
		t.Errorf("an unknown task: %s", rec.Body.String())
	}
}
