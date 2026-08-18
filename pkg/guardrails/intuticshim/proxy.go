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
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// maxBufferedBody bounds how much of a non-streaming response body this proxy buffers for
// DLP scanning/cost estimation — matches dlpMaxPayload's rationale (a latency/memory bound
// on RE2 matching, not a ReDoS safety requirement).
const maxBufferedBody = dlpMaxPayload

// defaultHoldTimeout is how long a HOLD verdict (DLP/loopBurn action=approve) waits before
// resolving to a fail-closed denial, when Proxy.HoldTimeout is unset. There is no durable
// ApprovalRequest object for a human to actually approve against yet (that's M18) — every
// hold today times out unconditionally, so this value is a placeholder chosen to be
// obviously non-instant without stalling a real agent's HTTP client indefinitely; M18
// replaces the unconditional sleep this constant bounds with a real wait-for-approval
// signal.
const defaultHoldTimeout = 30 * time.Second

// AuditEvent is one guardrail-verdict audit record. Emitted via Proxy.AuditFunc.
type AuditEvent struct {
	// Rule identifies which policy rule produced this event (e.g. "dlp.aws-access-key-id",
	// "loopburn.call rate exceeded").
	Rule string
	// Verdict is the disposition this event records (e.g. "HOLD_TIMEOUT").
	Verdict string
	// Reason is a human-readable explanation.
	Reason string
}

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

	// HoldTimeout bounds how long a HOLD verdict waits before resolving to a fail-closed
	// denial. Defaults to defaultHoldTimeout when zero; tests override it directly to
	// avoid waiting out a multi-second real timeout.
	HoldTimeout time.Duration

	// AuditFunc receives one AuditEvent per guardrail verdict worth recording (currently
	// only HOLD timeouts). Defaults to a structured log line when nil — see this field's
	// use in audit() for why: guardian has no real OTel exporter wired yet (only
	// cmd/usage-ingest/pkg/metering do), so a log line is the honest interim signal rather
	// than a fabricated span. Tests inject a capturing func.
	AuditFunc func(event AuditEvent)

	config     atomic.Pointer[Config]
	breaker    *CircuitBreaker
	errBreaker *ErrorRateBreaker
	now        func() time.Time // injectable for tests; defaults to time.Now
}

// NewProxy builds a Proxy from its initial config. Both circuit breakers' thresholds are
// fixed from this initial config for the sidecar's process lifetime — see this package's
// doc on why config hot-reload (SetConfig) only affects KillSwitch/DLP dynamically, not
// loop-burn/circuit-breaker thresholds.
func NewProxy(upstreamBaseURL, upstreamAPIKey string, cfg Config) *Proxy {
	p := &Proxy{UpstreamBaseURL: strings.TrimRight(upstreamBaseURL, "/"), UpstreamAPIKey: upstreamAPIKey}
	p.config.Store(&cfg)
	p.breaker = NewCircuitBreaker(cfg.LoopBurn.MaxCallsPerMin, cfg.LoopBurn.MaxUSDPerRun, cfg.LoopBurn.Action)
	p.errBreaker = NewErrorRateBreaker(
		cfg.CircuitBreaker.ErrorRatePercent, cfg.CircuitBreaker.WindowSeconds, cfg.CircuitBreaker.CooldownSeconds, cfg.CircuitBreaker.Action)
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
		if cfg.LoopBurn.Action == BreakerActionApprove {
			p.holdThenDeny(r.Context(), w, "loopburn", reason)
			return
		}
		writeError(w, http.StatusTooManyRequests, "circuit breaker: "+reason)
		return
	}
	if ok, reason := p.errBreaker.Allow(p.nowFunc()); !ok {
		// GuardrailCircuitBreakerSpec's action enum excludes "approve" (see its doc) —
		// an aggregate error-rate trip has no single request a human could approve, so
		// there is no hold branch here, only the plain denial.
		writeError(w, http.StatusTooManyRequests, "circuit breaker: "+reason)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBufferedBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "reading request body: "+err.Error())
		return
	}
	body, outcome, rule := p.applyDLP(r.Context(), cfg, body)
	switch outcome {
	case dlpBlock:
		writeError(w, http.StatusForbidden, "request blocked: DLP secret pattern detected")
		return
	case dlpHold:
		p.holdThenDeny(r.Context(), w, rule, "secret pattern detected")
		return
	}

	if cfg.PromptInjection.Enabled && cfg.Nemo.ShimURL != "" {
		result, err := nemoDetect(r.Context(), p.httpClient(), cfg, body)
		if err != nil {
			log.Printf("guardian: nemo-shim detect failed, failing closed: %v", err)
			writeError(w, http.StatusForbidden, "request blocked: prompt-injection check unavailable (fail-closed)")
			return
		}
		if result.Detected {
			writeError(w, http.StatusForbidden, "request blocked: prompt injection detected ("+result.Rule+")")
			return
		}
	}

	upstreamResp, err := p.forward(r, body)
	if err != nil {
		p.errBreaker.RecordResult(true, p.nowFunc())
		writeError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
		return
	}
	defer func() { _ = upstreamResp.Body.Close() }()
	p.errBreaker.RecordResult(upstreamResp.StatusCode >= http.StatusInternalServerError, p.nowFunc())

	if isStreaming(upstreamResp.Header.Get("Content-Type")) {
		relayStreaming(w, upstreamResp)
		return
	}
	p.relayBuffered(w, cfg, upstreamResp)
}

// dlpOutcome is applyDLP's disposition for one scanned payload.
type dlpOutcome int

const (
	dlpAllow dlpOutcome = iota
	dlpBlock
	// dlpHold is the D15 tri-state addition: action=approve holds the request instead of
	// an automatic redact/block. See holdThenDeny for the interim pre-M18 resolution.
	dlpHold
)

// applyDLP scans payload for secrets (guardian's own built-in regex engine, per cfg.DLP)
// and, when cfg.DLP.PII is set, additionally delegates PII detection to a real Presidio
// deployment (cfg.Presidio) — the two engines run sequentially, secrets first, so a
// PII/redact pass re-scans already-secret-redacted text rather than composing two
// independently-computed offset sets against the original payload (which would risk
// stale/overlapping spans once either pass rewrites the text). Returns the resulting body,
// the disposition, and (for dlpHold) which rule matched. A Presidio call that errors while
// actually configured (AnalyzerURL/AnonymizerURL set) fails closed — see this package's
// fail-closed-by-construction doc — rather than silently forwarding unscanned text.
func (p *Proxy) applyDLP(ctx context.Context, cfg Config, payload []byte) ([]byte, dlpOutcome, string) {
	text := payload

	if cfg.DLP.Secrets {
		matches := ScanSecrets(text)
		if len(matches) > 0 {
			switch cfg.DLP.Action {
			case DLPActionBlock:
				return text, dlpBlock, ""
			case DLPActionApprove:
				return text, dlpHold, "dlp." + matches[0].Rule
			default: // redact
				text = RedactSecrets(text, matches)
			}
		}
	}

	if cfg.DLP.PII && cfg.Presidio.AnalyzerURL != "" {
		results, err := PresidioAnalyze(ctx, p.httpClient(), cfg, text)
		if err != nil {
			log.Printf("guardian: presidio analyze failed, failing closed: %v", err)
			return text, dlpBlock, ""
		}
		if len(results) > 0 {
			switch cfg.DLP.Action {
			case DLPActionBlock:
				return text, dlpBlock, ""
			case DLPActionApprove:
				return text, dlpHold, "dlp.presidio." + results[0].EntityType
			default: // redact
				redacted, err := PresidioAnonymize(ctx, p.httpClient(), cfg, text, results)
				if err != nil {
					log.Printf("guardian: presidio anonymize failed, failing closed: %v", err)
					return text, dlpBlock, ""
				}
				text = redacted
			}
		}
	}

	return text, dlpAllow, ""
}

// holdThenDeny implements the D15 tri-state's interim pre-M18 semantics: a HOLD verdict
// (DLP/loopBurn action=approve) waits up to HoldTimeout for ctx to be cancelled — there is
// no durable ApprovalRequest object yet for anything to cancel it early via approval, so
// every hold today runs the full timeout and then resolves to a fail-closed denial
// (HIJACK-equivalent), never to allow. Emits one AuditEvent recording the timeout.
func (p *Proxy) holdThenDeny(ctx context.Context, w http.ResponseWriter, rule, reason string) {
	timeout := p.HoldTimeout
	if timeout <= 0 {
		timeout = defaultHoldTimeout
	}
	select {
	case <-ctx.Done():
	case <-time.After(timeout):
	}
	p.audit(AuditEvent{
		Rule: rule, Verdict: "HOLD_TIMEOUT",
		Reason: "held pending human approval; no ApprovalRequest mechanism exists yet (pre-M18) — resolved fail-closed after timeout: " + reason,
	})
	writeError(w, http.StatusForbidden, "request blocked: held for approval and timed out (fail-closed)")
}

// audit emits one AuditEvent via AuditFunc, defaulting to a structured log line.
func (p *Proxy) audit(event AuditEvent) {
	if p.AuditFunc != nil {
		p.AuditFunc(event)
		return
	}
	log.Printf("guardian audit: rule=%s verdict=%s reason=%q", event.Rule, event.Verdict, event.Reason)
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

	respBody, outcome, rule := p.applyDLP(upstreamResp.Request.Context(), cfg, respBody)
	switch outcome {
	case dlpBlock:
		writeError(w, http.StatusForbidden, "response blocked: DLP secret pattern detected")
		return
	case dlpHold:
		p.holdThenDeny(upstreamResp.Request.Context(), w, rule, "secret pattern detected")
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
