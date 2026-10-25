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

package intuticshim

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// keptAliveProxy holds every call that carries a secret, keeping a streamed one alive after
// 30 ms; decide, when set, is the approver's verdict after a delay.
func keptAliveProxy(t *testing.T, upstream http.HandlerFunc, verdict string, after time.Duration) *Proxy {
	t.Helper()
	up := newUpstream(t, upstream)
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending")
	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, up.URL, approvalsURL, cfg)
	p.keepaliveAfter, p.keepaliveEvery = 30*time.Millisecond, 20*time.Millisecond
	go func() {
		time.Sleep(after)
		mock.setPhase(verdict)
	}()
	return p
}

func heldCall(p *Proxy, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

const streamedSecret = `{"stream":true,"messages":[{"role":"user","content":"AKIAABCDEFGHIJKLMNOP"}]}`

func TestHeld_AStreamedCallIsKeptAliveThenAnswered(t *testing.T) {
	p := keptAliveProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
	}, "Approved", 150*time.Millisecond)
	rec := heldCall(p, "/v1/chat/completions", streamedSecret)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, content type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.HasPrefix(body, ": agentidp: held for approval (") || strings.Count(body, ": agentidp: held") < 2 {
		t.Errorf("no keepalives before the answer: %q", body)
	}
	if !strings.HasSuffix(body, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n") {
		t.Errorf("the upstream's events did not follow: %q", body)
	}
}

func TestHeld_ADenialAfterTheKeepaliveIsAnErrorEvent(t *testing.T) {
	never := func(http.ResponseWriter, *http.Request) { t.Error("a denied call reached the upstream") }
	p := keptAliveProxy(t, never, "Denied", 120*time.Millisecond)
	rec := heldCall(p, "/v1/chat/completions", streamedSecret)
	if body := rec.Body.String(); rec.Code != http.StatusOK ||
		!strings.HasSuffix(body, "data: {\"error\":{\"code\":403,\"message\":\"request blocked: approval denied or expired\",\"source\":\"guardian\"}}\n\n") {
		t.Errorf("OpenAI shape: %d %q", rec.Code, body)
	}

	p = keptAliveProxy(t, never, "Denied", 120*time.Millisecond)
	rec = heldCall(p, "/v1/messages", streamedSecret)
	if body := rec.Body.String(); !strings.HasSuffix(body,
		"event: error\ndata: {\"error\":{\"message\":\"request blocked: approval denied or expired\",\"type\":\"permission_error\"},\"type\":\"error\"}\n\n") {
		t.Errorf("Anthropic shape: %q", body)
	}
}

func TestHeld_AnUpstreamErrorAfterTheKeepaliveIsAnErrorEvent(t *testing.T) {
	p := keptAliveProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"budget exceeded"}}`))
	}, "Approved", 120*time.Millisecond)
	rec := heldCall(p, "/v1/chat/completions", streamedSecret)
	if body := rec.Body.String(); !strings.Contains(body, `data: {"error":{"code":429,"message":"upstream answered HTTP 429: budget exceeded"`) {
		t.Errorf("body %q", body)
	}
}

func TestHeld_AShortHoldOrAnUnstreamedCallKeepsItsStatus(t *testing.T) {
	never := func(http.ResponseWriter, *http.Request) { t.Error("a denied call reached the upstream") }
	// Decided before the first keepalive is due: answered as before.
	p := keptAliveProxy(t, never, "Denied", 0)
	p.keepaliveAfter = time.Second
	if rec := heldCall(p, "/v1/chat/completions", streamedSecret); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "held for approval") {
		t.Errorf("short hold: %d %q", rec.Code, rec.Body.String())
	}
	// A call that did not ask for a stream is never kept alive.
	p = keptAliveProxy(t, never, "Denied", 120*time.Millisecond)
	if rec := heldCall(p, "/v1/chat/completions", `{"messages":[{"role":"user","content":"AKIAABCDEFGHIJKLMNOP"}]}`); rec.Code != http.StatusForbidden ||
		strings.Contains(rec.Body.String(), "held for approval") {
		t.Errorf("unstreamed: %d %q", rec.Code, rec.Body.String())
	}
}
