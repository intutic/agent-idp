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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockApprovalsAPI stands in for internal/controller.ApprovalsAPIServer — a minimal
// POST-create/GET-poll double whose phase a test can flip mid-poll, and whose create
// behavior (fail, or 409-dedup) a test can control independently.
type mockApprovalsAPI struct {
	mu          sync.Mutex
	phase       string
	createCalls int
	failCreate  bool
	expiresAt   string
	getCalls    atomic.Int32
}

func newMockApprovalsAPI(t *testing.T) (*mockApprovalsAPI, string) {
	t.Helper()
	m := &mockApprovalsAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.createCalls++
		fail := m.failCreate
		m.mu.Unlock()
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		var body approvalCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		m.mu.Lock()
		expiresAt := m.expiresAt
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(approvalResponse{Namespace: "ns", Name: "the-request", Phase: "", ExpiresAt: expiresAt})
	})
	mux.HandleFunc("GET /v1/approvals/{namespace}/{name}", func(w http.ResponseWriter, r *http.Request) {
		m.getCalls.Add(1)
		m.mu.Lock()
		phase := m.phase
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(approvalResponse{Namespace: "ns", Name: "the-request", Phase: phase})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return m, srv.URL
}

func (m *mockApprovalsAPI) setPhase(phase string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phase = phase
}

func durableProxy(t *testing.T, upstreamURL, approvalsURL string, cfg Config) *Proxy {
	t.Helper()
	p := NewProxy(upstreamURL, testUpstreamKey, cfg)
	p.ApprovalsAPIURL = approvalsURL
	p.Namespace = "ns"
	p.AgentName = "agent"
	p.HoldTimeout = 2 * time.Second
	p.pollInterval = 20 * time.Millisecond
	return p
}

func TestProxy_DurableHold_ApprovedLetsRequestThrough(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending")

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)

	// Flip to Approved shortly after the create call, simulating a human deciding mid-hold.
	go func() {
		time.Sleep(50 * time.Millisecond)
		mock.setPhase("Approved")
	}()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (approved hold must let the request through)", rec.Code)
	}
	if mock.createCalls != 1 {
		t.Errorf("createCalls = %d, want 1", mock.createCalls)
	}
}

func TestProxy_DurableHold_DeniedBlocksRequest(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should never be called for a denied hold")
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending")

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)

	go func() {
		time.Sleep(50 * time.Millisecond)
		mock.setPhase("Denied")
	}()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
}

func TestProxy_DurableHold_CreateFailureFallsBackToInterimTimeout(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should never be called while held")
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.failCreate = true

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)
	p.HoldTimeout = 20 * time.Millisecond // shrink for this test — no durable path to wait on

	var events []AuditEvent
	var mu sync.Mutex
	p.AuditFunc = func(e AuditEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403 (fail-closed via the interim fallback)", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].Verdict != "HOLD_TIMEOUT" {
		t.Errorf("audit events = %+v, want exactly one HOLD_TIMEOUT (the interim fallback path, not the durable one)", events)
	}
}

func TestProxy_DurableHold_NeverResolvingPollTimesOutWithoutDoubleFallback(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should never be called while held")
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending") // never resolves

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)
	p.HoldTimeout = 100 * time.Millisecond
	p.pollInterval = 10 * time.Millisecond

	var events []AuditEvent
	var mu sync.Mutex
	p.AuditFunc = func(e AuditEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}

	start := time.Now()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))
	p.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	// Must resolve at roughly ONE HoldTimeout, not two (i.e. it must not fall back to the
	// separate interim timeout on top of the durable poll's own timeout).
	if elapsed > 3*p.HoldTimeout {
		t.Errorf("ServeHTTP took %v, want well under 2x HoldTimeout (%v) — looks like it fell back to a SECOND timeout", elapsed, p.HoldTimeout)
	}

	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, e := range events {
		if e.Verdict == "HOLD_POLL_TIMEOUT" {
			found = true
		}
		if e.Verdict == "HOLD_TIMEOUT" {
			t.Errorf("got a HOLD_TIMEOUT (interim-fallback) audit event; the durable path had already been attempted successfully and must not ALSO fall back")
		}
	}
	if !found {
		t.Errorf("audit events = %+v, want a HOLD_POLL_TIMEOUT", events)
	}
}

func TestProxy_DurableHold_DedupHitReusesSameApprovalRequest(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Approved") // simulates an already-resolved dedup hit, resolved instantly

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))

	start := time.Now()
	p.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Already-Approved at first check must resolve near-instantly, not wait a full
	// pollInterval tick first.
	if elapsed > p.pollInterval {
		t.Errorf("resolved in %v, want under one pollInterval (%v) — the immediate pre-loop check isn't working", elapsed, p.pollInterval)
	}
}

// A durable hold lasts until its ApprovalRequest expires, not HoldTimeout, and the session's
// holds list it meanwhile.
func TestProxy_DurableHold_LastsUntilExpiryAndIsListed(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending")
	mock.mu.Lock()
	mock.expiresAt = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	mock.mu.Unlock()
	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)
	p.HoldTimeout = 100 * time.Millisecond

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`))
		req.Header.Set(sessionHeader, "s-1")
		p.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	holds := func(session string) []Hold {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, HoldsPath+"?session="+session, nil))
		var out struct{ Holds []Hold }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		return out.Holds
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(holds("s-1")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the held call never appeared in its session's holds")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h := holds("s-1")[0]; h.Name != "the-request" || h.ExpiresAt == "" || h.Rule == "" {
		t.Errorf("hold = %+v", h)
	}
	if len(holds("another-session")) != 0 {
		t.Error("another session's holds list this call")
	}
	time.Sleep(300 * time.Millisecond) // well past HoldTimeout
	select {
	case code := <-done:
		t.Fatalf("the hold ended (%d) at HoldTimeout, before its ApprovalRequest expired", code)
	default:
	}
	mock.setPhase("Approved")
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("approved: status %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the approved call never went through")
	}
	if len(holds("s-1")) != 0 {
		t.Error("a resolved hold is still listed")
	}
}

// An ApprovalRequest that expires undecided fails its call shortly after the expiry.
func TestProxy_DurableHold_FailsAtExpiry(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})
	mock, approvalsURL := newMockApprovalsAPI(t)
	mock.setPhase("Pending")
	mock.mu.Lock()
	mock.expiresAt = time.Now().Add(time.Second).UTC().Format(time.RFC3339)
	mock.mu.Unlock()
	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionApprove
	p := durableProxy(t, upstream.URL, approvalsURL, cfg)
	p.holdGrace = 100 * time.Millisecond
	start := time.Now()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"message":"AKIAABCDEFGHIJKLMNOP"}`)))
	if rec.Code != http.StatusForbidden {
		t.Errorf("status %d, want 403 once the request expired", rec.Code)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("held %s, want about the request's one-second expiry", took)
	}
}
