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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testUpstreamKey = "sk-real-upstream-key"

func newUpstream(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testUpstreamKey {
			t.Errorf("Authorization forwarded to upstream = %q, want the swapped-in real key", got)
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func chatResponse(totalTokens int) string {
	return `{"model":"mockllm","usage":{"total_tokens":` + itoa(totalTokens) + `}}`
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func TestProxy_ForwardsAndSwapsCredential(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"model":"mockllm"}` {
			t.Errorf("upstream saw body %q", body)
		}
		_, _ = w.Write([]byte(chatResponse(10)))
	})

	p := NewProxy(upstream.URL, testUpstreamKey, Config{})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mockllm"}`))
	req.Header.Set("Authorization", "Bearer sk-agent-placeholder-not-real")
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestProxy_KillSwitchRefusesEverything(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should never be called when the kill switch is on")
	})

	p := NewProxy(upstream.URL, testUpstreamKey, Config{KillSwitch: true})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestProxy_CircuitBreakerRateLimit(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})

	cfg := Config{}
	cfg.LoopBurn.MaxCallsPerMin = 1
	cfg.LoopBurn.Action = BreakerActionBlock
	p := NewProxy(upstream.URL, testUpstreamKey, cfg)

	first := httptest.NewRecorder()
	p.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	if first.Code != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", first.Code)
	}

	second := httptest.NewRecorder()
	p.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	if second.Code != http.StatusTooManyRequests {
		t.Errorf("second call status = %d, want 429", second.Code)
	}
}

func TestProxy_CircuitBreakerKillLatchesPermanently(t *testing.T) {
	callCount := 0
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		_, _ = w.Write([]byte(chatResponse(1)))
	})

	cfg := Config{}
	cfg.LoopBurn.MaxCallsPerMin = 1
	cfg.LoopBurn.Action = BreakerActionKill
	p := NewProxy(upstream.URL, testUpstreamKey, cfg)

	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)))
	// The second call trips the breaker.
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)))

	if !p.breaker.Killed() {
		t.Fatal("expected the breaker to be killed after exceeding the call-rate limit in kill mode")
	}

	// Simulate the per-minute window rolling over — a "block" breaker would allow again,
	// a "kill" latch must not.
	p.breaker.windowStart = p.breaker.windowStart.Add(-2 * 60_000_000_000) // -2 minutes, in ns
	third := httptest.NewRecorder()
	p.ServeHTTP(third, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)))
	if third.Code != http.StatusTooManyRequests {
		t.Errorf("status after the window rolled over = %d, want 429 (latch must survive)", third.Code)
	}
	if callCount != 1 {
		t.Errorf("upstream was called %d times, want exactly 1 (before the breaker tripped)", callCount)
	}
}

func TestProxy_DLPRedactsSecretsInRequestBody(t *testing.T) {
	var sawBody string
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sawBody = string(b)
		_, _ = w.Write([]byte(chatResponse(1)))
	})

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionRedact
	p := NewProxy(upstream.URL, testUpstreamKey, cfg)

	body := `{"message":"my key is AKIAABCDEFGHIJKLMNOP, please use it"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(sawBody, "AKIAABCDEFGHIJKLMNOP") {
		t.Errorf("upstream received the unredacted secret: %s", sawBody)
	}
	if !strings.Contains(sawBody, "[REDACTED:aws-access-key-id]") {
		t.Errorf("expected a redaction placeholder in the forwarded body, got: %s", sawBody)
	}
}

func TestProxy_DLPBlocksWhenActionIsBlock(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should never be called when DLP blocks the request")
	})

	cfg := Config{}
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionBlock
	p := NewProxy(upstream.URL, testUpstreamKey, cfg)

	body := `{"message":"AKIAABCDEFGHIJKLMNOP"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
}

func TestProxy_StreamingResponseIsRelayedUnmodified(t *testing.T) {
	const sseBody = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseBody))
	})

	p := NewProxy(upstream.URL, testUpstreamKey, Config{})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.String() != sseBody {
		t.Errorf("streamed body = %q, want %q", rec.Body.String(), sseBody)
	}
}

func TestProxy_SetConfigHotSwapsKillSwitch(t *testing.T) {
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(chatResponse(1)))
	})

	p := NewProxy(upstream.URL, testUpstreamKey, Config{})

	first := httptest.NewRecorder()
	p.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)))
	if first.Code != http.StatusOK {
		t.Fatalf("status before kill-switch = %d, want 200", first.Code)
	}

	p.SetConfig(Config{KillSwitch: true})

	second := httptest.NewRecorder()
	p.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)))
	if second.Code != http.StatusServiceUnavailable {
		t.Errorf("status after hot-reloading the kill-switch = %d, want 503", second.Code)
	}
}
