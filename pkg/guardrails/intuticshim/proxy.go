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

// Package intuticshim implements guardian, Agent-IDP's first-party stand-in for the real
// Intutic guardrail proxy (see the implementation plan's D2 decision): a localhost reverse
// proxy the harness reaches via AGENTIDP_MODEL_BASE_URL instead of calling the model
// backend directly, so a later swap to the real Intutic image is a config-only change —
// this package replicates Intutic's own integration contract (a proxy the agent's
// placeholder credential can't bypass; the sidecar holds the real one) rather than
// inventing a new one.
//
// Fail-closed by construction: the agent container is never given a real upstream
// credential, only a placeholder (see KagentModelReconciler/SandboxReconciler's virtual-key
// wiring) — if guardian's own process is down, the agent's request simply gets connection
// refused, never a silent bypass straight to the model backend.
//
// SSE/streaming responses are relayed byte-for-byte without DLP scanning or cost
// accounting — buffering a full streamed response to scan it would defeat the point of
// streaming, and a real implementation needs incremental multi-chunk parsing (accumulating
// partial JSON across SSE frames, reading a possible trailing usage chunk) that is out of
// scope for this milestone. Streaming requests still pass through the kill-switch and
// circuit breaker's rate-limit check (both operate on the request, before any response
// bytes exist), just not the response-side DLP scan or per-call cost estimate.
package intuticshim

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// maxBufferedBody bounds how much of a non-streaming response body this proxy buffers for
// DLP scanning/cost estimation — matches dlpMaxPayload's rationale (a latency/memory bound
// on RE2 matching, not a ReDoS safety requirement).
const maxBufferedBody = dlpMaxPayload

// Proxy is guardian's sidecar-mode HTTP handler: kill-switch -> circuit breaker -> DLP
// (request) -> upstream forward with credential swap -> DLP (response) -> cost accounting.
type Proxy struct {
	// UpstreamBaseURL is where every request is forwarded (e.g. LiteLLM's OpenAI-compatible
	// endpoint). Required.
	UpstreamBaseURL string
	// UpstreamAPIKey is the real credential guardian holds and the agent container never
	// sees — every forwarded request's Authorization header is overwritten with this
	// value, so a request that somehow bypassed guardian (wrong base URL, direct call)
	// would carry only the agent's placeholder key and fail upstream. Required.
	UpstreamAPIKey string
	// HTTPClient is the client used to call UpstreamBaseURL. Defaults to a client with a
	// 30s timeout when nil (long enough for a non-streaming completion, short enough to
	// not hang a reconcile-adjacent health check indefinitely).
	HTTPClient *http.Client

	config  atomic.Pointer[Config]
	breaker *CircuitBreaker
	now     func() time.Time // injectable for tests; defaults to time.Now
}

// NewProxy builds a Proxy from its initial config. The circuit breaker's thresholds are
// fixed from this initial config for the sidecar's process lifetime — see this package's
// doc on why config hot-reload (SetConfig) only affects KillSwitch/DLP dynamically, not
// loop-burn thresholds.
func NewProxy(upstreamBaseURL, upstreamAPIKey string, cfg Config) *Proxy {
	p := &Proxy{UpstreamBaseURL: strings.TrimRight(upstreamBaseURL, "/"), UpstreamAPIKey: upstreamAPIKey}
	p.config.Store(&cfg)
	p.breaker = NewCircuitBreaker(cfg.LoopBurn.MaxCallsPerMin, cfg.LoopBurn.MaxUSDPerRun, cfg.LoopBurn.Action)
	return p
}

// SetConfig hot-swaps the live KillSwitch/DLP configuration — called by cmd/guardian's
// fsnotify watcher when the mounted guardian.yaml changes. Safe to call concurrently with
// ServeHTTP.
func (p *Proxy) SetConfig(cfg Config) { p.config.Store(&cfg) }

func (p *Proxy) currentConfig() Config { return *p.config.Load() }

func (p *Proxy) nowFunc() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *Proxy) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := p.currentConfig()

	if cfg.KillSwitch {
		writeError(w, http.StatusServiceUnavailable, "guardian kill-switch is active")
		return
	}
	if ok, reason := p.breaker.Allow(p.nowFunc()); !ok {
		writeError(w, http.StatusTooManyRequests, "circuit breaker: "+reason)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBufferedBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "reading request body: "+err.Error())
		return
	}
	body, blocked := p.applyDLP(cfg, body)
	if blocked {
		writeError(w, http.StatusForbidden, "request blocked: DLP secret pattern detected")
		return
	}

	upstreamResp, err := p.forward(r, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
		return
	}
	defer func() { _ = upstreamResp.Body.Close() }()

	if isStreaming(upstreamResp.Header.Get("Content-Type")) {
		relayStreaming(w, upstreamResp)
		return
	}
	p.relayBuffered(w, cfg, upstreamResp)
}

// applyDLP scans payload for secrets per cfg.DLP and returns the (possibly redacted) body
// and whether the request should be blocked outright.
func (p *Proxy) applyDLP(cfg Config, payload []byte) ([]byte, bool) {
	if !cfg.DLP.Secrets {
		return payload, false
	}
	matches := ScanSecrets(payload)
	if len(matches) == 0 {
		return payload, false
	}
	if cfg.DLP.Action == DLPActionBlock {
		return payload, true
	}
	return RedactSecrets(payload, matches), false
}

// forward builds and issues the upstream request, copying r's method/path/query/headers
// but overwriting Authorization with UpstreamAPIKey (see the type doc: this is the
// fail-closed credential swap).
func (p *Proxy) forward(r *http.Request, body []byte) (*http.Response, error) {
	url := p.UpstreamBaseURL + r.URL.Path
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building upstream request: %w", err)
	}
	req.Header = r.Header.Clone()
	req.Header.Set("Authorization", "Bearer "+p.UpstreamAPIKey)
	req.ContentLength = int64(len(body))

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// relayBuffered handles a non-streaming upstream response: DLP-scans it, estimates cost
// for the circuit breaker, and writes it to w.
func (p *Proxy) relayBuffered(w http.ResponseWriter, cfg Config, upstreamResp *http.Response) {
	respBody, err := io.ReadAll(io.LimitReader(upstreamResp.Body, maxBufferedBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "reading upstream response: "+err.Error())
		return
	}

	blocked := false
	respBody, blocked = p.applyDLP(cfg, respBody)
	if blocked {
		writeError(w, http.StatusForbidden, "response blocked: DLP secret pattern detected")
		return
	}

	p.breaker.RecordSpend(EstimateCostUSD(respBody))

	copyHeaders(w.Header(), upstreamResp.Header)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(respBody)))
	w.WriteHeader(upstreamResp.StatusCode)
	_, _ = w.Write(respBody)
}

// relayStreaming copies an SSE/streaming upstream response through unmodified — see this
// package's doc for why streaming responses skip DLP/cost accounting.
func relayStreaming(w http.ResponseWriter, upstreamResp *http.Response) {
	copyHeaders(w.Header(), upstreamResp.Header)
	w.WriteHeader(upstreamResp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, err := upstreamResp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func isStreaming(contentType string) bool {
	return strings.Contains(contentType, "text/event-stream")
}

func copyHeaders(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"source":"guardian"}}`, message)
}

// HealthCheck reports guardian's readiness — used for the sidecar's own /healthz probe.
// Always ready once constructed; guardian has no external dependency to be unready for
// (unlike the upstream it forwards to, whose availability is the caller's problem, not
// guardian's own health).
func HealthCheck(_ context.Context) error { return nil }
