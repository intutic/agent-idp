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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeResolver struct {
	targets []Target // returned in order; the last one repeats
	calls   atomic.Int32
	err     error
	agents  map[string]Target // ResolveAgent's answers, by "<ns>/<name>"
}

func (f *fakeResolver) ResolveAgent(_ context.Context, namespace, name string) (Target, error) {
	return f.agents[namespace+"/"+name], nil
}

func (f *fakeResolver) Resolve(context.Context, string, string) (Target, error) {
	n := int(f.calls.Add(1)) - 1
	if f.err != nil {
		return Target{}, f.err
	}
	if n >= len(f.targets) {
		n = len(f.targets) - 1
	}
	return f.targets[n], nil
}

func sessionRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(SessionHeader, "my-agent-session-abc123")
	req.Header.Set(AgentHeader, "team-a/my-agent")
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestRouter_ProxiesToSessionEndpoint(t *testing.T) {
	var gotPath, gotSession, gotHost, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotSession, gotHost = r.URL.Path, r.Header.Get(SessionHeader), r.Host
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"kind":"message"}}`))
	}))
	defer upstream.Close()

	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL}}}}
	rec := httptest.NewRecorder()
	req := sessionRequest(`{"jsonrpc":"2.0","id":1,"method":"message/send"}`)
	req.URL.Path = "/"
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"kind":"message"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/" || gotSession != "my-agent-session-abc123" || gotBody == "" {
		t.Errorf("upstream saw path=%q session=%q body=%q", gotPath, gotSession, gotBody)
	}
	if !strings.HasPrefix(upstream.URL, "http://"+gotHost) {
		t.Errorf("Host = %q, want the upstream's host (upstream %s)", gotHost, upstream.URL)
	}
}

func TestRouter_WaitsForNotReadyThenProxies(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer upstream.Close()
	res := &fakeResolver{targets: []Target{{Reason: "claim not ready"}, {Reason: "claim not ready"}, {Endpoint: upstream.URL}}}
	r := &Router{Resolver: res, ReadyTimeout: 5 * time.Second, PollInterval: 5 * time.Millisecond}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest("{}"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if res.calls.Load() != 3 {
		t.Errorf("resolver calls = %d, want 3 (two not-ready polls, then ready)", res.calls.Load())
	}
}

func TestRouter_NotReadyWithinBudgetIs503WithRetryAfter(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Reason: "WarmPoolNotFound"}}}, ReadyTimeout: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest("{}"))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("status %d Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), "WarmPoolNotFound") || !strings.Contains(rec.Body.String(), `"jsonrpc":"2.0"`) {
		t.Errorf("body %s should quote the resolver's reason inside a JSON-RPC error", rec.Body.String())
	}
}

func TestRouter_EndedSessionIs410(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Ended: true, Reason: "session ended"}}}}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest("{}"))
	if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "new contextId") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestRouter_MissingHeadersIs400(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: "http://unused"}}}}
	for _, drop := range []string{SessionHeader, AgentHeader} {
		req := sessionRequest(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{}}`)
		req.Header.Del(drop)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":-32600`) {
			t.Errorf("without %s: status %d body %s, want 400/-32600", drop, rec.Code, rec.Body.String())
		}
	}
}

// ARC-7/ARC-8: the ext-proc stamps no session on a request that is not a parseable
// message/send, so the router must give the answer the agent would have.
func TestRouter_UnroutedNonMessageSendGetsJSONRPCErrors(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: "http://unused"}}}}
	for body, wantCode := range map[string]string{
		`{"jsonrpc":"2.0","id":"u1","method":"tasks/fly","params":{}}`: `"code":-32601`,
		`{"jsonrpc":"2.0",`: `"code":-32700`,
	} {
		req := sessionRequest(body)
		req.Header.Del(SessionHeader)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), wantCode) {
			t.Errorf("%s: status %d body %s, want 200 with %s", body, rec.Code, rec.Body.String(), wantCode)
		}
	}
}

func TestRouter_RetriesConnectionRefusedThenSucceeds(t *testing.T) {
	// Reserve a port, close it, and only start listening after the first attempt has failed.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	go func() {
		time.Sleep(60 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("late")) })
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
		_ = srv.Serve(l)
	}()

	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: "http://" + addr}}},
		ReadyTimeout: 5 * time.Second, PollInterval: 20 * time.Millisecond}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest("{}"))
	if rec.Code != http.StatusOK || rec.Body.String() != "late" {
		t.Fatalf("status %d body %q, want the late-binding upstream's reply", rec.Code, rec.Body.String())
	}
}

func TestRouter_UpstreamDownIs502(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: "http://" + addr}}},
		ReadyTimeout: 30 * time.Millisecond, PollInterval: 10 * time.Millisecond}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest("{}"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
}

func TestParseAgentHeader(t *testing.T) {
	for v, ok := range map[string]bool{"ns/name": true, "ns": false, "/name": false, "ns/": false, "a/b/c": false} {
		if _, _, got := ParseAgentHeader(v); got != ok {
			t.Errorf("ParseAgentHeader(%q) ok = %v, want %v", v, got, ok)
		}
	}
}

type fakeActivity struct {
	mu      sync.Mutex
	touched []string
}

func (f *fakeActivity) Touch(_ context.Context, namespace, session string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touched = append(f.touched, namespace+"/"+session)
}

func TestRouter_KeepsALongRequestActive(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{}}`))
	}))
	defer upstream.Close()
	activity := &fakeActivity{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL}}}, Activity: activity, ActivityInterval: 20 * time.Millisecond}

	done := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), sessionRequest(`{"jsonrpc":"2.0","id":"1","method":"message/stream","params":{}}`))
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		activity.mu.Lock()
		n := len(activity.touched)
		activity.mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("touched %d times while the request was open, want it touched again on each interval", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-done
	activity.mu.Lock()
	after := len(activity.touched)
	activity.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	activity.mu.Lock()
	defer activity.mu.Unlock()
	if len(activity.touched) != after {
		t.Errorf("touched %d more times after the request ended", len(activity.touched)-after)
	}
}

func TestRouter_TouchesActivityForRoutedRequestsOnly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{}}`))
	}))
	defer upstream.Close()
	activity := &fakeActivity{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL}}}, Activity: activity}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := activity.touched; len(got) != 1 || got[0] != "team-a/my-agent-session-abc123" {
		t.Errorf("touched = %v, want exactly the routed session", got)
	}

	// A request without the routing headers never reaches a session, so it is nobody's activity.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"message/send"}`)))
	if got := activity.touched; len(got) != 1 {
		t.Errorf("an unrouted request must not touch any session; touched = %v", got)
	}

	// An ended session is answered 410 and is not activity either.
	r.Resolver = &fakeResolver{targets: []Target{{Ended: true}}}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, sessionRequest(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{}}`))
	if rec.Code != http.StatusGone || len(activity.touched) != 1 {
		t.Errorf("ended session: status = %d, touched = %v", rec.Code, activity.touched)
	}
}
