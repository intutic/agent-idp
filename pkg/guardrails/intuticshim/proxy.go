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
// SSE/streaming responses are relayed byte-for-byte without DLP scanning — buffering a
// full streamed response to scan it would defeat the point of streaming. Their cost IS
// counted: usageTap (stream_usage.go) reads the usage the events carry as they pass and
// reports it to the circuit breaker when the stream ends, so loopBurn's USD cap sees a
// streaming harness (Claude Code) the way it sees a buffered answer. Streaming requests
// also pass through the kill-switch and the breaker's rate-limit check, which operate on
// the request, before any response bytes exist.
package intuticshim

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/intutic/agent-idp/pkg/guardrails"
)

// maxBufferedBody bounds how much of a non-streaming response body this proxy buffers for
// DLP scanning/cost estimation — matches dlpMaxPayload's rationale (a latency/memory bound
// on RE2 matching, not a ReDoS safety requirement).
const maxBufferedBody = dlpMaxPayload

// defaultHoldTimeout bounds a HOLD verdict (DLP/loopBurn action=approve) when
// Proxy.HoldTimeout is unset: with the approvals API configured it is how long the proxy
// polls the ApprovalRequest for a decision before failing closed; without it (or when the
// request could not be created) it is how long the hold waits before the fail-closed
// denial. 30 s is short enough not to stall an agent's HTTP client, long enough for an
// approver who is already watching the inbox.
const defaultHoldTimeout = 30 * time.Second

// sessionHeader is the request header the M15 gateway ext-proc hook sets on a harness's
// INBOUND A2A call (see pkg/gatewayextproc.SessionHeader — duplicated here rather than
// imported, matching this codebase's established small-constant-duplication convention
// for avoiding an awkward cross-package dependency; both must change together). Guardian
// never sees that inbound request directly — it only ever sees the harness's own SEPARATE
// outbound call to this proxy — so this value only reaches guardian at all once the harness
// itself forwards it, per pkg/harness/contract.go's propagation contract (found live, Aug
// 2026: this propagation didn't exist anywhere until this milestone added it end to end).
const sessionHeader = "x-agentidp-session"

// litellmSessionMetadataKey is the request-body "metadata" field LiteLLM promotes to its
// own standalone "metadata.spend_logs_metadata" OTel span attribute — LiteLLM's documented
// per-request custom-metadata passthrough (see pkg/metering/mapper.go's attrKeySessionID
// doc for the read side). Live-verified (Aug 2026) against LiteLLM v1.97.0 with a debug
// span-attribute dump: two other paths were tried and rejected first — a plain custom
// header is captured into "metadata.requester_custom_headers", and any OTHER custom body
// field (including an earlier "metadata.session_id" attempt) lands in the catch-all
// "metadata.requester_metadata" — but BOTH of those come through as a Python dict's repr()
// string ("{'session_id': 'x'}", single-quoted, not JSON), not a cleanly parseable value.
// spend_logs_metadata is the one field LiteLLM promotes to its own top-level span
// attribute — and critically, ONLY when the value assigned to it is itself a bare JSON
// string (not an object): assign a string here and it survives as string_value:"<id>"
// directly; assign a nested object and it too becomes a stringified Python repr like the
// other two paths. So this field carries the session ID's raw string value directly, not a
// {"session_id": ...} wrapper.
const litellmSessionMetadataKey = "spend_logs_metadata"

// AuditEvent is one guardrail-verdict audit record: every decision this proxy makes that
// changes, blocks or holds a model call (a clean pass-through is not a decision). Emitted via
// Proxy.AuditFunc; cmd/guardian forwards them as decision logs (pkg/metering/decisionlog).
type AuditEvent struct {
	// Rule identifies which policy rule produced this event (e.g. "dlp.aws-access-key-id",
	// "loopburn", "promptinjection.<rule>", "killswitch").
	Rule string
	// Verdict is the disposition this event records: ENHANCE (redacted), KILL (blocked),
	// HOLD_CREATED/HOLD_APPROVED/HOLD_DENIED/HOLD_TIMEOUT (the approval path's outcomes) and,
	// behind the Intutic proxy, its refusals: HIJACK (the answer replaced), HOLD, REASK.
	Verdict string
	// Reason is a human-readable explanation.
	Reason string
	// Direction is "request" (the agent's call) or "response" (the model's reply).
	Direction string
	// Session is the AgentSession the call carried (x-agentidp-session), when any.
	Session string
}

// Verdict values an AuditEvent records for the proxy's own inline decisions.
const (
	auditEnhance = "ENHANCE"
	auditKill    = "KILL"
)

// Proxy is guardian's sidecar-mode HTTP handler: kill-switch -> circuit breaker -> DLP
// (request) -> upstream forward with credential swap -> DLP (response) -> cost accounting.
type Proxy struct {
	// UpstreamBaseURL is where every request is forwarded (e.g. LiteLLM's OpenAI-compatible
	// endpoint). Empty sends each request to https:// its own host: the egress gateway's
	// vendor interception, where the request's host is the vendor's.
	UpstreamBaseURL string
	// UpstreamAPIKey is the real credential guardian holds and the agent container never
	// sees — every forwarded request's Authorization header is overwritten with this
	// value, so a request that somehow bypassed guardian (wrong base URL, direct call)
	// would carry only the agent's placeholder key and fail upstream. Required.
	UpstreamAPIKey string
	// Credentials, when set, are a vendor's credential headers (VendorConfig.Credentials): the
	// first is set on every forwarded request and any other the request carries is replaced,
	// each with Credential's key, in place of the Bearer swap. The body is then forwarded as
	// it came, with no session metadata: a vendor's API may refuse a field it does not know.
	Credentials []VendorCredential
	// Placeholder, set for a vendor whose key header is not known (VendorConfig.Placeholder), is
	// replaced by the key wherever a forwarded request carries it: in any header, and in a JSON
	// body.
	Placeholder string
	// Credential returns the vendor's key, read where the gateway's Secret is mounted, so a
	// rotated key reaches a running gateway. Used with Credentials or Placeholder.
	Credential func() (string, error)
	// HTTPClient is the client for the guardian's own side calls: Presidio, nemo-shim and the
	// approvals API. Defaults to a client with a 30s timeout when nil, so a slow guardrail
	// service cannot hold a model call forever.
	HTTPClient *http.Client
	// UpstreamClient is the client that forwards model calls to UpstreamBaseURL. It has no
	// deadline of its own when nil (found 2026-10-24: the 30s side-call client cut every model
	// call, and every streamed answer, that ran longer): a completion takes as long as the
	// model does, and the call ends when the harness's request does (its turn timeout).
	UpstreamClient *http.Client

	// HoldTimeout bounds how long a HOLD verdict waits before resolving to a fail-closed
	// denial. Defaults to defaultHoldTimeout when zero; tests override it directly to
	// avoid waiting out a multi-second real timeout. Also bounds the M18/D15 durable path's
	// own polling loop (see resolveHold's doc) — once an ApprovalRequest is created, this
	// is how long guardian polls it before giving up and failing closed, same as the
	// pre-M18 interim behavior's own timeout semantics.
	HoldTimeout time.Duration

	// ApprovalsAPIURL is the operator's ApprovalsAPIServer base URL (M18/D15) — when set
	// (alongside Namespace/AgentName), a HOLD verdict creates a durable ApprovalRequest and
	// polls it for a real human decision instead of unconditionally sleeping out
	// HoldTimeout. Empty disables the durable path entirely, preserving this proxy's
	// original pre-M18 behavior exactly (the fallback every M18 hold also degrades to when
	// the durable path itself is unavailable — see resolveHold's doc).
	ApprovalsAPIURL string
	// Namespace and AgentName identify this ManagedAgent to the durable-approval path —
	// POSTed verbatim as /v1/approvals' namespace/agentRef fields.
	Namespace string
	AgentName string
	// pollInterval is the durable path's own poll cadence — a field (not a package const)
	// purely so tests can shrink it well below its 2s production default without waiting
	// out real wall-clock time.
	pollInterval time.Duration
	// holdGrace, when set, replaces defaultHoldGrace (tests).
	holdGrace time.Duration
	// keepaliveAfter and keepaliveEvery, when set, replace the held-call keepalive's (tests).
	keepaliveAfter, keepaliveEvery time.Duration

	// AuditFunc receives one AuditEvent per guardrail decision (redactions, blocks, breaker
	// trips, holds and their outcomes). Defaults to a structured log line when nil;
	// cmd/guardian sets it to also post decision logs to usage-ingest. Tests inject a
	// capturing func.
	AuditFunc func(event AuditEvent)

	config     atomic.Pointer[Config]
	breaker    *CircuitBreaker
	errBreaker *ErrorRateBreaker
	now        func() time.Time // injectable for tests; defaults to time.Now

	holdsMu sync.Mutex
	holds   map[string][]Hold // by session: the durable holds its calls wait on now

	// gateHolds are the holds the agent's Intutic gates recorded with this guardian (gates.go).
	gateHolds gateHolds

	// relayToken authenticates the guardian's calls to its own relay through the Intutic proxy
	// (IntuticRelay): random per process, never leaving the pod.
	relayToken string
}

// HoldsPath is where a harness asks which of its session's model calls are held for approval
// (GET, ?session=<id>): the guardian answers {"holds": [Hold...]}. A harness running a task
// reports them to the task's client, which then knows the task waits on a person (contract
// 0.3, §3a). Served on the proxy's own port, which only the harness reaches.
const HoldsPath = "/agentidp/v1/holds"

// Hold is one model call held for a durable approval.
type Hold struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Rule      string `json:"rule"`
	Reason    string `json:"reason"`
	Since     string `json:"since"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// NewProxy builds a Proxy from its initial config. Both circuit breakers' thresholds are
// fixed from this initial config for the sidecar's process lifetime — see this package's
// doc on why config hot-reload (SetConfig) only affects KillSwitch/DLP dynamically, not
// loop-burn/circuit-breaker thresholds.
func NewProxy(upstreamBaseURL, upstreamAPIKey string, cfg Config) *Proxy {
	p := &Proxy{UpstreamBaseURL: strings.TrimRight(upstreamBaseURL, "/"), UpstreamAPIKey: upstreamAPIKey, relayToken: rand.Text()}
	p.config.Store(&cfg)
	p.breaker = NewCircuitBreaker(cfg.LoopBurn.MaxCallsPerMin, cfg.LoopBurn.MaxUSDPerRun, cfg.LoopBurn.Action)
	p.breaker.SetSessionCap(cfg.LoopBurn.MaxCallsPerSession)
	p.errBreaker = NewErrorRateBreaker(
		cfg.CircuitBreaker.ErrorRatePercent, cfg.CircuitBreaker.WindowSeconds, cfg.CircuitBreaker.CooldownSeconds, cfg.CircuitBreaker.Action)
	return p
}

// SetConfig hot-swaps the live KillSwitch/DLP configuration — called by cmd/guardian's
// fsnotify watcher when the mounted guardian.yaml changes. Safe to call concurrently with
// ServeHTTP.
func (p *Proxy) SetConfig(cfg Config) {
	p.config.Store(&cfg)
	p.breaker.SetSessionCap(cfg.LoopBurn.MaxCallsPerSession)
}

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

func (p *Proxy) upstreamClient() *http.Client {
	if p.UpstreamClient != nil {
		return p.UpstreamClient
	}
	return http.DefaultClient
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == HoldsPath {
		p.serveHolds(w, r)
		return
	}
	if p.ServeGates(w, r) {
		return
	}
	cfg := p.currentConfig()
	session := r.Header.Get(sessionHeader)
	decide := func(rule, verdict, reason string) {
		p.audit(AuditEvent{Rule: rule, Verdict: verdict, Reason: reason, Direction: string(guardrails.DirectionRequest), Session: session})
	}

	if cfg.CallerBearerRequired && !ownBearer(r, cfg) {
		writeError(w, http.StatusUnauthorized, "present the agent's own model key (status.modelAccess.apiKeySecret) as a Bearer token")
		return
	}
	if cfg.KillSwitch {
		decide("killswitch", auditKill, "guardian kill-switch is active")
		writeError(w, http.StatusServiceUnavailable, "guardian kill-switch is active")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBufferedBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "reading request body: "+err.Error())
		return
	}
	// Every answer from here goes through hw: a hold keeps a streamed call alive (held.go).
	hw := p.newHeldResponse(w, r.URL.Path, body)
	if ok, reason := p.breaker.Allow(p.nowFunc()); !ok {
		if cfg.LoopBurn.Action == BreakerActionApprove {
			if !p.resolveHold(r.Context(), hw, "loopburn", reason, session) {
				return
			}
			// Approved: a human explicitly authorized this one call past the breaker's own
			// trip — continue processing normally. The breaker's own state is untouched, so
			// the NEXT call still re-evaluates it fresh.
		} else {
			decide("loopburn", auditKill, reason)
			hw.fail(deniedStatus(p.breaker.Killed()), "circuit breaker: "+reason)
			return
		}
	}
	if ok, reason := p.errBreaker.Allow(p.nowFunc()); !ok {
		// GuardrailCircuitBreakerSpec's action enum excludes "approve" (see its doc) —
		// an aggregate error-rate trip has no single request a human could approve, so
		// there is no hold branch here, only the plain denial.
		decide("circuitbreaker", auditKill, reason)
		hw.fail(http.StatusTooManyRequests, "circuit breaker: "+reason)
		return
	}
	// ManagedAgent.spec.guardrails.maxLoopIterations: one session's call budget, counted only
	// for calls that name their session (see Config.LoopBurn.MaxCallsPerSession).
	if ok, reason := p.breaker.AllowSession(session); !ok {
		if cfg.LoopBurn.Action == BreakerActionApprove {
			if !p.resolveHold(r.Context(), hw, "loopburn", reason, session) {
				return
			}
		} else {
			decide("maxLoopIterations", auditKill, reason)
			hw.fail(http.StatusTooManyRequests, "circuit breaker: "+reason)
			return
		}
	}

	body, outcome, rule := p.applyDLP(r.Context(), cfg, body)
	switch outcome {
	case dlpBlock:
		decide(rule, auditKill, "DLP pattern detected")
		hw.fail(http.StatusForbidden, "request blocked: DLP secret pattern detected")
		return
	case dlpRedact:
		decide(rule, auditEnhance, "DLP pattern redacted")
	case dlpHold:
		if !p.resolveHold(r.Context(), hw, rule, "secret pattern detected", session) {
			return
		}
		// Approved: body is the ORIGINAL, unredacted text (applyDLP never rewrites it for
		// dlpHold — only the `default: redact` branch does) — proceed with it as-is, a
		// human explicitly authorized forwarding it unredacted.
	}

	if cfg.PromptInjection.Enabled && cfg.Nemo.ShimURL != "" {
		result, err := nemoDetect(r.Context(), p.httpClient(), cfg, body)
		if err != nil {
			log.Printf("guardian: nemo-shim detect failed, failing closed: %v", err)
			decide("promptinjection.unavailable", auditKill, "prompt-injection check unavailable (fail-closed): "+err.Error())
			hw.fail(http.StatusForbidden, "request blocked: prompt-injection check unavailable (fail-closed)")
			return
		}
		if result.Detected {
			decide("promptinjection."+result.Rule, auditKill, "prompt injection detected")
			hw.fail(http.StatusForbidden, "request blocked: prompt injection detected ("+result.Rule+")")
			return
		}
	}

	var gemini *geminiCall
	if cfg.Intutic {
		var done bool
		if body, gemini, done = p.intuticGemini(hw, r, body); done {
			return
		}
	}
	if !p.vendor() {
		body = injectSession(r, body, session)
	}
	if cfg.Intutic {
		if session != "" {
			// The Intutic proxy keys its per-session state (the tool sequence its loop
			// detectors read) by this header: without it every conversation is one session.
			r.Header.Set(intuticSessionHeader, session)
		}
		r.Header.Set(intuticRelayHeader, p.relayToken)
	}

	upstreamResp, err := p.forward(r, body)
	if err != nil {
		p.errBreaker.RecordResult(true, p.nowFunc())
		hw.fail(http.StatusBadGateway, "upstream request failed: "+err.Error())
		return
	}
	defer func() { _ = upstreamResp.Body.Close() }()
	p.errBreaker.RecordResult(upstreamResp.StatusCode >= http.StatusInternalServerError, p.nowFunc())

	if isStreaming(upstreamResp.Header.Get("Content-Type")) {
		// Count what the model produced against the loopBurn USD cap as the stream passes (stream_usage.go).
		upstreamResp.Body = newUsageTap(upstreamResp.Body, p.breaker.RecordSpend)
		if cfg.Intutic {
			p.readIntuticStream(upstreamResp, session, gemini)
		}
		hw.relayStream(upstreamResp)
		return
	}
	p.relayBuffered(hw, cfg, upstreamResp, session, gemini)
}

// readIntuticStream wraps a streamed answer from the Intutic proxy: its refusals recorded as
// they pass and, for a Gemini call, translated back to Gemini's stream.
func (p *Proxy) readIntuticStream(upstreamResp *http.Response, session string, gemini *geminiCall) {
	upstreamResp.Body = p.watchIntuticStream(upstreamResp.Body, session)
	if gemini == nil {
		return
	}
	upstreamResp.Body = newGeminiStream(upstreamResp.Body, *gemini)
	upstreamResp.Header.Del("Content-Length")
	if !gemini.sse {
		upstreamResp.Header.Set("Content-Type", "application/json")
	}
}

// ownBearer reports whether r carries a key of its own: a Bearer token that is not the
// placeholder the operator hands callers holding none.
func ownBearer(r *http.Request, cfg Config) bool {
	token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return isBearer && token != "" && token != cfg.PlaceholderBearer
}

// intuticGemini readies a Gemini API call for the Intutic proxy (gemini.go): a model call is
// translated to Chat Completions, answering its body and the call to translate the answer for;
// any other Gemini call goes past the proxy, to the router through the relay, and done says it was
// answered. Other calls pass as they came.
func (p *Proxy) intuticGemini(hw *heldResponse, r *http.Request, body []byte) (out []byte, gemini *geminiCall, done bool) {
	call, isGemini, generation := geminiGeneration(r)
	switch {
	case generation:
		chat, err := geminiToChat(call, body)
		if err != nil {
			hw.fail(http.StatusBadRequest, err.Error())
			return nil, nil, true
		}
		r.URL.Path, r.URL.RawQuery = geminiChatPath, ""
		return chat, &call, false
	case isGemini:
		r.Header.Set(intuticRelayHeader, p.relayToken)
		upstreamResp, err := p.forwardTo(IntuticRelayURL, r, body)
		if err != nil {
			hw.fail(http.StatusBadGateway, "upstream request failed: "+err.Error())
			return nil, nil, true
		}
		defer func() { _ = upstreamResp.Body.Close() }()
		hw.relayStream(upstreamResp)
		return nil, nil, true
	}
	return body, nil, false
}

// dlpOutcome is applyDLP's disposition for one scanned payload.
type dlpOutcome int

const (
	dlpAllow dlpOutcome = iota
	dlpBlock
	// dlpHold is the D15 tri-state addition: action=approve holds the request instead of
	// an automatic redact/block. See resolveHold for how a hold actually gets resolved.
	dlpHold
	// dlpRedact is a pass with the text rewritten — a decision worth logging, unlike dlpAllow.
	dlpRedact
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
	outcome, rule := dlpAllow, ""

	if cfg.DLP.Secrets {
		matches := ScanSecrets(text)
		if len(matches) > 0 {
			rule = "dlp." + matches[0].Rule
			switch cfg.DLP.Action {
			case DLPActionBlock:
				return text, dlpBlock, rule
			case DLPActionApprove:
				return text, dlpHold, rule
			default: // redact
				text = RedactSecrets(text, matches)
				outcome = dlpRedact
			}
		}
	}

	if cfg.DLP.PII && cfg.Presidio.AnalyzerURL != "" {
		results, err := PresidioAnalyze(ctx, p.httpClient(), cfg, text)
		if err != nil {
			log.Printf("guardian: presidio analyze failed, failing closed: %v", err)
			return text, dlpBlock, "dlp.presidio.unavailable"
		}
		if len(results) > 0 {
			piiRule := "dlp.presidio." + results[0].EntityType
			switch cfg.DLP.Action {
			case DLPActionBlock:
				return text, dlpBlock, piiRule
			case DLPActionApprove:
				return text, dlpHold, piiRule
			default: // redact
				redacted, err := PresidioAnonymize(ctx, p.httpClient(), cfg, text, results)
				if err != nil {
					log.Printf("guardian: presidio anonymize failed, failing closed: %v", err)
					return text, dlpBlock, "dlp.presidio.unavailable"
				}
				text = redacted
				outcome = dlpRedact
				if rule == "" {
					rule = piiRule
				}
			}
		}
	}

	return text, outcome, rule
}

// injectSessionMetadata merges {"session_id": sessionID} into payload's top-level "metadata"
// object (creating it if absent, preserving any other keys already there) — see
// litellmSessionMetadataKey's doc for why this specific body field, not a header. Best-
// effort and pure observability plumbing, never a guardrail decision (matches
// pkg/gatewayextproc's own "session minting is a pure observability side effect" doc): a
// missing sessionID or a payload this can't parse as the expected JSON object is returned
// unchanged rather than blocking or corrupting the request.
func injectSessionMetadata(payload []byte, sessionID string) []byte {
	return setSessionField(payload, sessionID, "metadata")
}

// injectSession puts the session id where LiteLLM reads it for this API.
func injectSession(r *http.Request, payload []byte, sessionID string) []byte {
	if isMessagesAPI(r) {
		return injectMessagesSessionMetadata(payload, sessionID)
	}
	return injectSessionMetadata(payload, sessionID)
}

// isMessagesAPI reports an Anthropic Messages API call (/v1/messages, which Claude Code makes).
func isMessagesAPI(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/v1/messages")
}

// injectMessagesSessionMetadata is injectSessionMetadata for the Anthropic Messages API. That body's
// "metadata" is Anthropic's own (user_id only) and LiteLLM ignores a spend_logs_metadata put there,
// so the call would be billed to the agent and to no session. LiteLLM reads litellm_metadata on this
// route and records the same bare string (live-verified against LiteLLM, 2026-11-03), and the caller's
// own "metadata" is left exactly as it sent it.
func injectMessagesSessionMetadata(payload []byte, sessionID string) []byte {
	return setSessionField(payload, sessionID, "litellm_metadata")
}

func setSessionField(payload []byte, sessionID, field string) []byte {
	if sessionID == "" {
		return payload
	}
	var envelope map[string]any
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return payload
	}
	metadata, ok := envelope[field].(map[string]any)
	if !ok {
		metadata = map[string]any{}
	}
	metadata[litellmSessionMetadataKey] = sessionID
	envelope[field] = metadata
	out, err := json.Marshal(envelope)
	if err != nil {
		return payload
	}
	return out
}

// resolveHold is the single entry point every HOLD call site in this file uses (D15's tri-
// state: DLP/loopBurn action=approve). It blocks until the hold resolves — durably via a
// real ApprovalRequest (M18) when ApprovalsAPIURL/Namespace/AgentName are all set, falling
// back to "wait out HoldTimeout, then fail closed" otherwise
// (unconfigured, or the durable path's own create call fails for any reason — a network
// error, the operator unreachable, or no ApprovalPolicy matching this hold at all; guardian
// has no way to distinguish those cases from here, and none of them warrant a HARD error
// over the same graceful degradation this proxy has always had) — and returns whether the
// request may proceed.
//
// Deliberately writes the caller's HTTP response itself when (and only when) the answer is
// deny, returning false so the caller can just `if !p.resolveHold(...) { return }` — every
// call site used to duplicate that response-writing after an unconditional-deny
// holdThenDeny; now they don't, and an approved hold lets the caller's own code continue
// processing the request/response normally instead of guardian synthesizing one.
func (p *Proxy) resolveHold(ctx context.Context, hw *heldResponse, rule, reason, session string) bool {
	stop := hw.keepalive("agentidp: held for approval (" + rule + ")")
	if p.ApprovalsAPIURL != "" && p.Namespace != "" && p.AgentName != "" {
		if approved, attempted := p.tryDurableHold(ctx, rule, reason, session); attempted {
			stop()
			if !approved {
				hw.fail(http.StatusForbidden, "request blocked: approval denied or expired")
			}
			return approved
		}
	}

	timeout := p.HoldTimeout
	if timeout <= 0 {
		timeout = defaultHoldTimeout
	}
	select {
	case <-ctx.Done():
	case <-time.After(timeout):
	}
	stop()
	p.audit(AuditEvent{
		Rule: rule, Verdict: "HOLD_TIMEOUT", Direction: string(guardrails.DirectionRequest), Session: session,
		Reason: "held pending human approval; no ApprovalRequest was created (unconfigured or unreachable) — resolved fail-closed after timeout: " + reason,
	})
	hw.fail(http.StatusForbidden, "request blocked: held for approval and timed out (fail-closed)")
	return false
}

// approvalCreateRequest/approvalResponse mirror internal/controller/approvalsapi.go's own
// wire types exactly (duplicated, not imported: this package cannot depend on
// internal/controller — guardian is a separate binary with no Kubernetes client at all, see
// this package's own doc on D15's "guardian holds no kubeconfig" constraint. Both sides
// must change together).
type approvalCreateRequest struct {
	Namespace string          `json:"namespace"`
	AgentRef  string          `json:"agentRef"`
	Signature string          `json:"signature"`
	Subject   approvalSubject `json:"subject"`
}

type approvalSubject struct {
	Kind        string   `json:"kind"`
	Tool        string   `json:"tool,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	RiskClasses []string `json:"riskClasses,omitempty"`
}

type approvalResponse struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// defaultHoldGrace is how long past an ApprovalRequest's expiry guardian keeps polling it: the
// operator, not guardian, moves it to Expired, and that takes a reconcile.
const defaultHoldGrace = 30 * time.Second

// serveHolds answers HoldsPath.
func (p *Proxy) serveHolds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	p.holdsMu.Lock()
	holds := append([]Hold{}, p.holds[r.URL.Query().Get("session")]...)
	p.holdsMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"holds": holds})
}

// trackHold records a call's hold under its session until the returned release is called.
func (p *Proxy) trackHold(session string, h Hold) (release func()) {
	p.holdsMu.Lock()
	defer p.holdsMu.Unlock()
	if p.holds == nil {
		p.holds = map[string][]Hold{}
	}
	p.holds[session] = append(p.holds[session], h)
	return func() {
		p.holdsMu.Lock()
		defer p.holdsMu.Unlock()
		list := p.holds[session]
		for i := range list {
			if list[i] == h {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(p.holds, session)
		} else {
			p.holds[session] = list
		}
	}
}

// tryDurableHold POSTs a held request to ApprovalsAPIURL, keyed by rule as the dedup
// signature (see internal/controller/approvalsapi.go's own 409-dedup doc): every hold
// tripping the SAME rule within its ApprovalPolicy's TTL collapses onto ONE pending
// ApprovalRequest rather than spawning a new one per call — the request BODY itself isn't
// hashed, since guardian's holds aren't a single identifiable tool call the way a gateway-
// ext-proc-brokered ToolCall is (see M18.7); "the same category of violation recurred" is
// the meaningful dedup key here, not "the exact same bytes recurred". attempted is false
// only when the create call itself never got a usable ApprovalRequest identity to poll
// (network error, non-2xx/409 status, or a response this can't parse) — the caller falls
// back to the interim timeout in that case. Once attempted is true, this polls GET
// /v1/approvals/<ns>/<name> every pollInterval (default 2s) until HoldTimeout elapses or
// the phase turns terminal; an unresolved poll loop at timeout returns (false, true) — a
// definitive fail-closed deny, not a second fallback to the interim path (that would double
// the wait for no benefit).
func (p *Proxy) tryDurableHold(ctx context.Context, rule, reason, session string) (approved, attempted bool) {
	createBody, err := json.Marshal(approvalCreateRequest{
		Namespace: p.Namespace,
		AgentRef:  p.AgentName,
		Signature: rule,
		Subject:   approvalSubject{Kind: "ModelCall", Summary: reason, RiskClasses: []string{rule}},
	})
	if err != nil {
		return false, false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.ApprovalsAPIURL+"/v1/approvals", bytes.NewReader(createBody))
	if err != nil {
		return false, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient().Do(req)
	if err != nil {
		log.Printf("guardian: creating ApprovalRequest failed, falling back to interim hold timeout: %v", err)
		return false, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		log.Printf("guardian: creating ApprovalRequest returned HTTP %d, falling back to interim hold timeout", resp.StatusCode)
		return false, false
	}
	var ar approvalResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil || ar.Name == "" {
		log.Printf("guardian: decoding ApprovalRequest creation response failed, falling back to interim hold timeout: %v", err)
		return false, false
	}

	p.audit(AuditEvent{Rule: rule, Verdict: "HOLD_CREATED", Reason: fmt.Sprintf("ApprovalRequest %s/%s: %s", ar.Namespace, ar.Name, reason),
		Direction: string(guardrails.DirectionRequest), Session: session})

	interval := p.pollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	// The ApprovalRequest's own expiry bounds the hold (found 2026-10-24: a 30s cap failed every
	// hold an approver took longer than half a minute to answer, whatever its policy's TTL).
	// The call also ends when the harness's request does; a harness that gives up and retries
	// rejoins this same ApprovalRequest (the create call's dedup on rule).
	timeout := p.HoldTimeout
	if timeout <= 0 {
		timeout = defaultHoldTimeout
	}
	if exp, err := time.Parse(time.RFC3339, ar.ExpiresAt); err == nil {
		grace := p.holdGrace
		if grace <= 0 {
			grace = defaultHoldGrace
		}
		timeout = time.Until(exp) + grace
	}
	hold := Hold{Namespace: ar.Namespace, Name: ar.Name, Rule: rule, Reason: reason,
		Since: time.Now().UTC().Format(time.RFC3339), ExpiresAt: ar.ExpiresAt}
	defer p.trackHold(session, hold)()

	// A single real-wall-clock deadline via context.WithTimeout, not p.nowFunc() (that
	// field exists only to let the circuit breakers' rate-window math be tested without
	// real sleeps — mixing it with the ticker/timer calls below, which genuinely cannot be
	// injected, would let a test's mocked clock silently disagree with how long this loop
	// actually blocks). Tests needing to control this loop's own duration shrink
	// HoldTimeout/pollInterval directly instead, same as the pre-M18 interim timeout above
	// already does.
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// A 409-dedup hit may already be resolved (created by an earlier, still-open hold) —
	// check once immediately rather than waiting out a full pollInterval first.
	if approved, done := p.checkApproval(pollCtx, rule, ar.Namespace, ar.Name, session); done {
		return approved, true
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			p.audit(AuditEvent{
				Rule: rule, Verdict: "HOLD_POLL_TIMEOUT", Direction: string(guardrails.DirectionRequest), Session: session,
				Reason: fmt.Sprintf("ApprovalRequest %s/%s never resolved within %s", ar.Namespace, ar.Name, timeout),
			})
			return false, true
		case <-ticker.C:
			if approved, done := p.checkApproval(pollCtx, rule, ar.Namespace, ar.Name, session); done {
				return approved, true
			}
		}
	}
}

// checkApproval polls one ApprovalRequest and, if it has reached a terminal phase, audits
// and reports the outcome. done is false while still Pending (or on a transient poll
// error) — the caller keeps waiting, never treating either as a reason to abandon the hold
// early.
func (p *Proxy) checkApproval(ctx context.Context, rule, namespace, name, session string) (approved, done bool) {
	phase, ok := p.pollApproval(ctx, namespace, name)
	if !ok {
		return false, false
	}
	switch phase {
	case "Approved":
		p.audit(AuditEvent{Rule: rule, Verdict: "HOLD_APPROVED", Reason: fmt.Sprintf("ApprovalRequest %s/%s", namespace, name),
			Direction: string(guardrails.DirectionRequest), Session: session})
		return true, true
	case "Denied", "Expired":
		p.audit(AuditEvent{Rule: rule, Verdict: "HOLD_" + strings.ToUpper(phase), Reason: fmt.Sprintf("ApprovalRequest %s/%s", namespace, name),
			Direction: string(guardrails.DirectionRequest), Session: session})
		return false, true
	default:
		return false, false
	}
}

// pollApproval fetches one ApprovalRequest's current phase. ok is false on any transport/
// decode error — treated by the caller as "not resolved yet," not as a reason to abandon
// the poll loop early (a transient network blip mid-hold must not flip a hold to denied).
func (p *Proxy) pollApproval(ctx context.Context, namespace, name string) (phase string, ok bool) {
	url := fmt.Sprintf("%s/v1/approvals/%s/%s", p.ApprovalsAPIURL, namespace, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", false
	}
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var ar approvalResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		return "", false
	}
	return ar.Phase, true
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
	return p.forwardTo(p.UpstreamBaseURL, r, body)
}

// forwardTo is forward to base in place of UpstreamBaseURL.
func (p *Proxy) forwardTo(base string, r *http.Request, body []byte) (*http.Response, error) {
	if base == "" {
		base = "https://" + r.Host
	}
	url := base + r.URL.Path
	query := r.URL.Query()
	query.Del("key") // Gemini's API key, as a client may send it: only the placeholder
	if q := query.Encode(); q != "" {
		url += "?" + q
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building upstream request: %w", err)
	}
	req.Header = r.Header.Clone()
	if p.vendor() {
		req.Header.Del(sessionHeader) // the platform's own: the vendor has no use for it
		key, err := p.swapVendorCredential(req.Header)
		if err != nil {
			return nil, err
		}
		if p.Placeholder != "" {
			body = bytes.ReplaceAll(body, []byte(p.Placeholder), []byte(key))
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		req.ContentLength = int64(len(body))
		return p.upstreamClient().Do(req)
	}
	// The credential boundary: the caller never reaches the upstream with its own token —
	// unless Config.PassthroughBearer says a real one (not the placeholder) is the platform's
	// own per-session key and must go through as it is.
	cfg := p.currentConfig()
	token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	passthrough := cfg.PassthroughBearer && isBearer && token != "" && token != cfg.PlaceholderBearer
	if !passthrough {
		req.Header.Set("Authorization", "Bearer "+p.UpstreamAPIKey)
	}
	// Where the other APIs' clients put their key (Anthropic's, Gemini's, Azure OpenAI's):
	// the placeholder at most, and the upstream takes its key as a Bearer.
	for _, h := range []string{"X-Api-Key", "X-Goog-Api-Key", "Api-Key"} {
		req.Header.Del(h)
	}
	req.ContentLength = int64(len(body))

	resp, err := p.upstreamClient().Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// vendor reports whether p forwards to a vendor (the egress gateway's interception) rather than
// to the model router.
func (p *Proxy) vendor() bool { return len(p.Credentials) > 0 || p.Placeholder != "" }

// swapVendorCredential puts the vendor's key on h and returns it: its first credential header
// always, any other of its headers h already carries replaced, and the placeholder replaced in any
// header carrying it. The sandbox holds only a placeholder, so a header left as it came would
// carry nothing the vendor accepts.
func (p *Proxy) swapVendorCredential(h http.Header) (string, error) {
	key, err := p.Credential()
	if err != nil {
		return "", fmt.Errorf("reading the vendor credential: %w", err)
	}
	for i, c := range p.Credentials {
		if i == 0 || h.Get(c.Header) != "" {
			h.Set(c.Header, c.Prefix+key)
		}
	}
	if p.Placeholder != "" {
		for name, values := range h {
			for j, v := range values {
				h[name][j] = strings.ReplaceAll(v, p.Placeholder, key)
			}
		}
	}
	return key, nil
}

// relayBuffered handles a non-streaming upstream response: DLP-scans it, estimates cost
// for the circuit breaker, and writes it to w.
func (p *Proxy) relayBuffered(hw *heldResponse, cfg Config, upstreamResp *http.Response, session string, gemini *geminiCall) {
	respBody, err := io.ReadAll(io.LimitReader(upstreamResp.Body, maxBufferedBody+1))
	if err != nil {
		hw.fail(http.StatusBadGateway, "reading upstream response: "+err.Error())
		return
	}

	if cfg.Intutic {
		p.auditIntuticResponse(upstreamResp, respBody, session)
	}
	respBody, outcome, rule := p.applyDLP(upstreamResp.Request.Context(), cfg, respBody)
	switch outcome {
	case dlpBlock:
		p.audit(AuditEvent{Rule: rule, Verdict: auditKill, Reason: "DLP pattern detected in the reply",
			Direction: string(guardrails.DirectionResponse), Session: session})
		hw.fail(http.StatusForbidden, "response blocked: DLP secret pattern detected")
		return
	case dlpRedact:
		p.audit(AuditEvent{Rule: rule, Verdict: auditEnhance, Reason: "DLP pattern redacted from the reply",
			Direction: string(guardrails.DirectionResponse), Session: session})
	case dlpHold:
		if !p.resolveHold(upstreamResp.Request.Context(), hw, rule, "secret pattern detected", session) {
			return
		}
		// Approved: respBody is already the original, unredacted response text — relay it.
	}

	p.breaker.RecordSpend(EstimateCostUSD(respBody))
	if gemini != nil {
		// The caller asked in Gemini's API: its answer, refusals and errors included, in Gemini's.
		respBody = chatToGemini(upstreamResp.StatusCode, respBody)
		upstreamResp.Header.Set("Content-Type", "application/json")
		if gemini.stream && gemini.sse {
			// A streamed call answered whole (an error, a refusal): one event.
			if upstreamResp.StatusCode < http.StatusBadRequest {
				respBody = append(append([]byte("data: "), respBody...), "\n\n"...)
				upstreamResp.Header.Set("Content-Type", "text/event-stream")
			}
		} else if gemini.stream {
			respBody = append(append([]byte("["), respBody...), ']')
		}
	}

	if hw.headersSent() {
		// A streamed call kept alive through its hold, answered without a stream: an error.
		upstreamResp.Body = io.NopCloser(bytes.NewReader(respBody))
		hw.failUpstream(upstreamResp)
		return
	}
	copyHeaders(hw.Header(), upstreamResp.Header)
	hw.Header().Set("Content-Length", fmt.Sprintf("%d", len(respBody)))
	hw.WriteHeader(upstreamResp.StatusCode)
	_, _ = hw.Write(respBody)
}

// relayStreaming copies an SSE/streaming upstream response through unmodified — see this
// package's doc for why streaming responses skip the DLP scan (their cost is counted by
// usageTap, which wraps the body before it gets here).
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

// deniedStatus is the status for a call the loopBurn breaker refuses. A killed session (the latch) never
// recovers, so it is 403: clients retry a 429 with backoff (Claude Code, the OpenAI and Anthropic SDKs),
// which left a capped turn hanging until its own timeout instead of failing at once. A "block" denial is a
// rate limit that can clear, so it stays 429.
func deniedStatus(killed bool) int {
	if killed {
		return http.StatusForbidden
	}
	return http.StatusTooManyRequests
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

// IntuticReady reports whether the Intutic proxy beside the guardian answers, when the config
// routes calls through it (nil otherwise): it is the pod's, listening on the pod's localhost,
// where the kubelet's probes do not reach, so the guardian's own readiness stands for it.
func (p *Proxy) IntuticReady(ctx context.Context) error {
	if !p.currentConfig().Intutic {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, IntuticProxyURL+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("the Intutic proxy is not answering: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the Intutic proxy answers its health check %d", resp.StatusCode)
	}
	return nil
}
