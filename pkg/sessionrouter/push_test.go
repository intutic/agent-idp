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
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type memPush struct {
	mu   sync.Mutex
	cfgs map[PushTask][]PushConfig
	done []PushTask
}

func (m *memPush) Put(_ context.Context, s PushScope, c PushConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfgs == nil {
		m.cfgs = map[PushTask][]PushConfig{}
	}
	k := PushTask{s, c.TaskID}
	for i, old := range m.cfgs[k] {
		if old.ID == c.ID {
			m.cfgs[k][i] = c
			return nil
		}
	}
	m.cfgs[k] = append(m.cfgs[k], c)
	return nil
}

func (m *memPush) List(_ context.Context, s PushScope, task string) ([]PushConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]PushConfig(nil), m.cfgs[PushTask{s, task}]...), nil
}

func (m *memPush) Delete(_ context.Context, s PushScope, task, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := PushTask{s, task}
	for i, c := range m.cfgs[k] {
		if c.ID == id {
			m.cfgs[k] = append(m.cfgs[k][:i], m.cfgs[k][i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (m *memPush) Pending(context.Context) ([]PushTask, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PushTask
	for k, v := range m.cfgs {
		if len(v) > 0 {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *memPush) Done(_ context.Context, s PushScope, task string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.cfgs, PushTask{s, task})
	m.done = append(m.done, PushTask{s, task})
	return nil
}

func (m *memPush) ended() []PushTask {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]PushTask(nil), m.done...)
}

// pushHarness answers tasks/get for t1, and a resubscribe to it: working, then completed after
// release.
func pushHarness(t *testing.T, release chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Params["id"] != "t1" {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"task not found"}}`)
			return
		}
		switch req.Method {
		case "tasks/get":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"kind":"task","id":"t1","status":{"state":"working"}}}`)
		case "tasks/resubscribe":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"kind\":\"task\",\"id\":\"t1\",\"status\":{\"state\":\"working\"}}}\n\n")
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":"+
				"{\"kind\":\"status-update\",\"taskId\":\"t1\",\"final\":true,\"status\":{\"state\":\"completed\"}}}\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type received struct {
	mu     sync.Mutex
	bodies []string
	tokens []string
}

func receiver(t *testing.T) (*httptest.Server, *received) {
	t.Helper()
	got := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.mu.Lock()
		got.bodies = append(got.bodies, string(b))
		got.tokens = append(got.tokens, r.Header.Get("X-A2A-Notification-Token")+"|"+r.Header.Get("Authorization"))
		got.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func (g *received) snapshot() ([]string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.bodies...), append([]string(nil), g.tokens...)
}

func loopback() []*net.IPNet {
	_, n, _ := net.ParseCIDR("127.0.0.0/8")
	return []*net.IPNet{n}
}

func call(r *Router, body string) map[string]any {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(body))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func TestPush_ConfigsAndDelivery(t *testing.T) {
	release := make(chan struct{})
	harness := pushHarness(t, release)
	recv, got := receiver(t)
	store := &memPush{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: harness.URL, Agent: "my-agent"}}},
		Push: &Push{Store: store, AllowCIDRs: loopback()}}
	task := ScopeTaskID("my-agent-session-abc123", "t1")

	out := call(r, `{"jsonrpc":"2.0","id":1,"method":"tasks/pushNotificationConfig/set","params":{"taskId":"`+task+`",
		"pushNotificationConfig":{"id":"c1","url":"`+recv.URL+`/hook","token":"tok-1","authentication":{"schemes":["Bearer"],"credentials":"secret"}}}}`)
	res, _ := out["result"].(map[string]any)
	if res["taskId"] != task || res["pushNotificationConfig"].(map[string]any)["url"] != recv.URL+"/hook" {
		t.Fatalf("set: %v", out)
	}
	if strings.Contains(mustJSON(out), "secret") {
		t.Error("a push config's credentials were echoed back")
	}
	scope := PushScope{"team-a", "my-agent", "my-agent-session-abc123"}
	if cfgs, _ := store.List(context.Background(), scope, "t1"); len(cfgs) != 1 || cfgs[0].Credentials != "secret" {
		t.Fatalf("stored under the harness's id: %+v", cfgs)
	}

	// get and list, v0.3 shapes.
	get := `{"jsonrpc":"2.0","id":2,"method":"tasks/pushNotificationConfig/get","params":{"id":"` + task + `","pushNotificationConfigId":"c1"}}`
	if out := call(r, get); out["result"] == nil {
		t.Errorf("get: %v", out)
	}
	if out := call(r, `{"jsonrpc":"2.0","id":3,"method":"tasks/pushNotificationConfig/list","params":{"id":"`+task+`"}}`); len(out["result"].([]any)) != 1 {
		t.Errorf("list: %v", out)
	}

	// The task's events reach the receiver, scoped as the caller knows them, with the token and
	// the credentials; its end ends the delivery and forgets the callbacks.
	deadline := time.Now().Add(5 * time.Second)
	for bodies, _ := got.snapshot(); len(bodies) == 0; bodies, _ = got.snapshot() {
		if time.Now().After(deadline) {
			t.Fatal("no notification arrived")
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	for len(store.ended()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the delivery did not end with the task")
		}
		time.Sleep(20 * time.Millisecond)
	}
	bodies, tokens := got.snapshot()
	if len(bodies) != 2 || !strings.Contains(bodies[0], `"id":"`+task+`"`) || !strings.Contains(bodies[1], `"state":"completed"`) {
		t.Errorf("notifications: %q", bodies)
	}
	if tokens[0] != "tok-1|Bearer secret" {
		t.Errorf("headers: %q", tokens[0])
	}
}

func TestPush_RefusesCallbacksItWillNotCall(t *testing.T) {
	harness := pushHarness(t, make(chan struct{}))
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: harness.URL, Agent: "my-agent"}}}, Push: &Push{Store: &memPush{}}}
	task := ScopeTaskID("my-agent-session-abc123", "t1")
	for url, want := range map[string]string{
		"http://127.0.0.1:9/hook": "does not call", // loopback, not allowed
		"http://10.0.0.5/hook":    "does not call", // the cluster's network
		"http://1.1.1.1/hook":     "must be https", // public, plain http
		"ftp://example.com/x":     "not an http(s) URL",
	} {
		out := call(r, `{"jsonrpc":"2.0","id":1,"method":"CreateTaskPushNotificationConfig","params":{"taskId":"`+task+`","id":"c","url":"`+url+`"}}`)
		if !strings.Contains(mustJSON(out), want) {
			t.Errorf("%s: %v, want %q", url, out, want)
		}
	}
	// A task the harness does not know takes no callback.
	r.Push.AllowCIDRs = loopback()
	unknown := ScopeTaskID("my-agent-session-abc123", "nope")
	out := call(r, `{"jsonrpc":"2.0","id":1,"method":"CreateTaskPushNotificationConfig","params":{"taskId":"`+unknown+`","url":"http://127.0.0.1:9/"}}`)
	if !strings.Contains(mustJSON(out), "task not found") {
		t.Errorf("unknown task: %v", out)
	}
	// Without Push, the methods are not supported.
	r.Push = nil
	out = call(r, `{"jsonrpc":"2.0","id":1,"method":"GetTaskPushNotificationConfig","params":{"taskId":"t1","id":"c"}}`)
	if !strings.Contains(mustJSON(out), "-32003") {
		t.Errorf("unconfigured: %v", out)
	}
}

func TestPush_V1AndDelete(t *testing.T) {
	harness := pushHarness(t, make(chan struct{}))
	store := &memPush{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: harness.URL, Agent: "my-agent"}}},
		Push: &Push{Store: store, AllowCIDRs: loopback(), Leading: func() bool { return false }}}
	task := ScopeTaskID("my-agent-session-abc123", "t1")
	out := call(r, `{"jsonrpc":"2.0","id":1,"method":"CreateTaskPushNotificationConfig","params":{"taskId":"`+task+`","id":"c1","url":"http://127.0.0.1:9/h",
		"authentication":{"scheme":"Basic","credentials":"x"}}}`)
	if res, _ := out["result"].(map[string]any); res["taskId"] != task || res["url"] != "http://127.0.0.1:9/h" {
		t.Fatalf("v1 set: %v", out)
	}
	out = call(r, `{"jsonrpc":"2.0","id":2,"method":"ListTaskPushNotificationConfigs","params":{"taskId":"`+task+`"}}`)
	if len(out["result"].(map[string]any)["configs"].([]any)) != 1 {
		t.Errorf("v1 list: %v", out)
	}
	call(r, `{"jsonrpc":"2.0","id":3,"method":"DeleteTaskPushNotificationConfig","params":{"taskId":"`+task+`","id":"c1"}}`)
	if cfgs, _ := store.List(context.Background(), PushScope{"team-a", "my-agent", "my-agent-session-abc123"}, "t1"); len(cfgs) != 0 {
		t.Errorf("after delete: %+v", cfgs)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestPush_AnAgentsOwnTasks(t *testing.T) {
	release := make(chan struct{})
	harness := pushHarness(t, release)
	recv, got := receiver(t)
	store := &memPush{}
	r := &Router{Resolver: &fakeResolver{agents: map[string]Target{"team-a/solo": {Endpoint: harness.URL, Agent: "solo"}}},
		Push: &Push{Store: store, AllowCIDRs: loopback()}}
	agentCall := func(body string) map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, AgentPath("team-a", "solo"), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	out := agentCall(`{"jsonrpc":"2.0","id":1,"method":"tasks/pushNotificationConfig/set","params":{"taskId":"t1",
		"pushNotificationConfig":{"id":"c1","url":"` + recv.URL + `/hook"}}}`)
	if out["result"] == nil {
		t.Fatalf("set: %v", out)
	}
	time.Sleep(200 * time.Millisecond)
	if out := agentCall(`{"jsonrpc":"2.0","id":2,"method":"tasks/pushNotificationConfig/list","params":{"id":"t1"}}`); len(out["result"].([]any)) != 1 {
		t.Fatalf("list while the task runs: %v", out)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for len(store.ended()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the delivery did not end with the task")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if bodies, _ := got.snapshot(); len(bodies) != 2 {
		t.Errorf("notifications %q", bodies)
	}
}
