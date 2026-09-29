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
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// versionedAgent is an A2A server that answers one version only, echoing the text it gets and
// recording the session header each call carried.
type versionedAgent struct {
	mu       sync.Mutex
	sessions []string
}

func (a *versionedAgent) execute(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if v, ok := ec.ServiceParams.Get(SessionHeader); ok {
			a.mu.Lock()
			a.sessions = append(a.sessions, v[0])
			a.mu.Unlock()
		}
		var text strings.Builder
		for _, p := range ec.Message.Parts {
			if t, ok := p.Content.(a2a.Text); ok {
				text.WriteString(string(t))
			}
		}
		msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("echo: "+text.String()))
		msg.ContextID = ec.ContextID
		yield(msg, nil)
	}
}

func startVersionedAgent(t *testing.T, version string) (*versionedAgent, string) {
	t.Helper()
	a := &versionedAgent{}
	h := a2asrv.NewHandler(a2asrv.AgentExecutorFunc(a.execute))
	srv := a2asrv.NewJSONRPCHandler(h)
	if version == A2AVersion03 {
		srv = a2av0.NewJSONRPCHandler(h)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return a, ts.URL + "/"
}

func post(r http.Handler, path, body string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v[0])
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

const (
	v1Send = `{"jsonrpc":"2.0","id":"a","method":"SendMessage",` +
		`"params":{"message":{"role":"ROLE_USER","messageId":"m1","contextId":"c-1","parts":[{"text":"hi"}]}}}`
	v1Stream = `{"jsonrpc":"2.0","id":"b","method":"SendStreamingMessage",` +
		`"params":{"message":{"role":"ROLE_USER","messageId":"m2","parts":[{"text":"streamed"}]}}}`
	v03Send = `{"jsonrpc":"2.0","id":"c","method":"message/send",` +
		`"params":{"message":{"kind":"message","role":"user","messageId":"m3","contextId":"c-3","parts":[{"kind":"text","text":"old"}]}}}`
	v03Stream = `{"jsonrpc":"2.0","id":"d","method":"message/stream",` +
		`"params":{"message":{"kind":"message","role":"user","messageId":"m4","parts":[{"kind":"text","text":"old stream"}]}}}`
	agentRoute = "/agents/team-a/legacy/"
)

func TestTranslate_V1ClientToV03Upstream(t *testing.T) {
	agent, url := startVersionedAgent(t, A2AVersion03)
	r := &Router{Resolver: &fakeResolver{agents: map[string]Target{
		"team-a/legacy": {Agent: "legacy", Endpoint: url, Versions: []string{A2AVersion03}},
	}}}
	session := http.Header{SessionHeader: {"sess-1"}}

	rec := post(r, agentRoute, v1Send, session)
	if b := rec.Body.String(); !strings.Contains(b, `"message":{`) || !strings.Contains(b, `"ROLE_AGENT"`) ||
		!strings.Contains(b, "echo: hi") || !strings.Contains(b, `"contextId":"c-1"`) || !strings.Contains(b, `"id":"a"`) {
		t.Errorf("v1.0 SendMessage to a v0.3 upstream: %d %s", rec.Code, b)
	}
	rec = post(r, agentRoute, v1Stream, session)
	if b := rec.Body.String(); !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(b, `"message":{`) || !strings.Contains(b, "echo: streamed") {
		t.Errorf("v1.0 SendStreamingMessage to a v0.3 upstream: %s", b)
	}
	rec = post(r, agentRoute, v03Send, session)
	if b := rec.Body.String(); !strings.Contains(b, `"kind":"message"`) || !strings.Contains(b, "echo: old") {
		t.Errorf("v0.3 message/send, the upstream's own version, is proxied: %s", b)
	}
	if len(agent.sessions) != 3 || agent.sessions[0] != "sess-1" || agent.sessions[2] != "sess-1" {
		t.Errorf("the upstream saw sessions %v, want the session header on every call", agent.sessions)
	}
}

func TestTranslate_V03ClientToV1Upstream(t *testing.T) {
	_, url := startVersionedAgent(t, A2AVersion10)
	r := &Router{Resolver: &fakeResolver{agents: map[string]Target{
		"team-a/legacy": {Agent: "legacy", Endpoint: url, Versions: []string{A2AVersion10}},
	}}}
	rec := post(r, agentRoute, v03Send, nil)
	if b := rec.Body.String(); !strings.Contains(b, `"kind":"message"`) || !strings.Contains(b, `"role":"agent"`) ||
		!strings.Contains(b, "echo: old") || !strings.Contains(b, `"contextId":"c-3"`) {
		t.Errorf("v0.3 message/send to a v1.0 upstream: %d %s", rec.Code, b)
	}
	rec = post(r, agentRoute, v03Stream, nil)
	if b := rec.Body.String(); !strings.Contains(b, "data: ") || !strings.Contains(b, "echo: old stream") {
		t.Errorf("v0.3 message/stream to a v1.0 upstream: %s", b)
	}
	rec = post(r, agentRoute, `{"jsonrpc":"2.0","id":9,"method":"no/such-method"}`, nil)
	if !strings.Contains(rec.Body.String(), `-32601`) {
		t.Errorf("an unknown v0.3 method through the translation: %s", rec.Body.String())
	}
}

func TestTranslate_SessionTargetWithDeclaredVersions(t *testing.T) {
	_, url := startVersionedAgent(t, A2AVersion03)
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: strings.TrimSuffix(url, "/"), Agent: "my-agent", Versions: []string{A2AVersion03}}}}}
	rec := post(r, "/", v1Send, http.Header{SessionHeader: {testSession}, AgentHeader: {"team-a/my-agent"}})
	if b := rec.Body.String(); !strings.Contains(b, `"ROLE_AGENT"`) || !strings.Contains(b, "echo: hi") {
		t.Errorf("a session whose sandbox speaks v0.3, called in v1.0: %s", b)
	}
}

func TestAgentMode_UnknownAgentAndPaths(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{agents: map[string]Target{}}}
	if rec := post(r, "/agents/team-a/nobody/", v1Send, nil); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown agent: %d %s", rec.Code, rec.Body.String())
	}
	for path, want := range map[string][3]string{
		"/agents/ns/a/":            {"ns", "a", "/"},
		"/agents/ns/a/x/y":         {"ns", "a", "/x/y"},
		"/agents/ns/a":             {"ns", "a", "/"},
		"/agents/ns//":             {},
		"/a2a/ns/a/":               {},
		"/agents/ns/a/.well-known": {"ns", "a", "/.well-known"},
	} {
		ns, name, rest, ok := parseAgentPath(path)
		if got := [3]string{ns, name, rest}; ok != (want != [3]string{}) || (ok && got != want) {
			t.Errorf("parseAgentPath(%q) = %v %v, want %v", path, got, ok, want)
		}
	}
	if AgentPath("ns", "a") != "/agents/ns/a/" {
		t.Errorf("AgentPath = %q", AgentPath("ns", "a"))
	}
}
