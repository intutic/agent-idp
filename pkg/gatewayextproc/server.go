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

// Package gatewayextproc implements agentgateway's ext_proc hook (M15/D14) — the real
// Envoy external-processing gRPC protocol (envoy.service.ext_proc.v3.ExternalProcessor;
// agentgateway's Rust proxy implements the same wire protocol despite not being Envoy
// itself, confirmed live against agentgateway v1.4.1's AgentgatewayPolicy CRD schema,
// Aug 2026) — calling pkg/guardrails with M14's fully-mapped config. It is the inbound
// layer of guardrail enforcement: guardian (pkg/guardrails/intuticshim) fronts every
// agent's own outbound model calls — as a sidecar in a per-agent sandbox pod, as a per-agent
// Deployment for kagent-routed agents (internal/controller/guardian.go) — while this
// package sits in the gateway's request path and, as a side effect of running at the
// gateway rather than per-agent, uniformly covers every harness type without per-pod
// injection. A shared warm pool's fixed template carries no guardian; admission refuses
// guardrails with one.
//
// Scope boundary (deliberate, not an oversight): this hook inspects the INBOUND message/send
// request body (the prompt/task text arriving at an agent) and, since Slice A3, the OUTBOUND
// reply (handleResponseBody) — not an agent's own model calls, which guardian fronts. A
// different, complementary protection point, not a replacement.
//
// Fail-open, unlike guardian: an unresolvable ManagedAgent/GuardrailPolicy, an
// unregistered provider, or a transient provider error (e.g. Presidio unreachable) all
// result in the request being allowed through unmodified, not blocked. This deliberately
// differs from intuticshim's fail-closed-by-construction ethos (documented there because
// guardian is REPLACING a real credential boundary): this hook is a NET-NEW protection
// layer over traffic that previously had zero enforcement, so failing open never regresses
// below the pre-M15 status quo, while failing closed here would turn a gateway/K8s-API
// hiccup into an outage for every kagent-routed agent in the cluster.
package gatewayextproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/metering/callspan"
	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

// PolicyResolver resolves the guardrails Provider/Config governing namespace/name's
// inbound traffic. ok is false when guardrails aren't requested, misconfigured, or the
// provider isn't registered — all treated as "nothing to enforce" by Server, per this
// package's fail-open doc.
type PolicyResolver interface {
	Resolve(ctx context.Context, namespace, name string) (provider guardrails.Provider, cfg guardrails.GuardrailConfig, ok bool, err error)
}

// Server implements extprocv3.ExternalProcessorServer. Sessions is nil-safe (session
// minting simply doesn't happen, matching PolicyResolver's own nil-safety) — a deployment
// can run the guardrail hook without the session broker, but not the reverse, since
// minting a session is meaningless without knowing which ManagedAgent it belongs to (the
// same agent-path resolution guardrail evaluation already needs).
type Server struct {
	extprocv3.UnimplementedExternalProcessorServer
	Resolver PolicyResolver
	Sessions SessionBroker
	// Cards serves A2A discovery documents from AgentCards (M22 — see card.go). Nil leaves
	// card requests to the agents themselves.
	Cards CardSource

	// ApprovalsAPIURL is the operator's ApprovalsAPIServer base URL (M18/D15 — see
	// pkg/guardrails/intuticshim.Proxy's field of the same name for the shared design
	// doc). Empty preserves this hook's original pre-M18 HOLD behavior exactly: resolve
	// immediately to blocked, no ApprovalRequest created. Unlike intuticshim, this NEVER
	// blocks waiting for a decision (see handleRequestBody's HOLD case doc for why ext_proc
	// specifically can't stall a proxied stream) — it makes one short, bounded create-or-
	// check call and immediately continues or blocks based on whatever it learns right
	// then; a request that's still Pending resolves to blocked exactly as before, and a
	// RETRY of the same held call (naturally deduped onto the SAME ApprovalRequest by
	// verdict.Rule, see resolveHold) succeeds once a human has since approved it.
	ApprovalsAPIURL string
	// HTTPClient calls ApprovalsAPIURL. Defaults to a client with approvalsAPITimeout when
	// nil.
	HTTPClient *http.Client
	// Verdicts, when set, records the approval verdicts callers send on their tasks
	// (verdict.go); unset, such a send goes on to the agent like any other.
	Verdicts Verdicts

	// Decisions receives one record per verdict that changed, blocked or held traffic, in
	// either direction (Slice G decision logs; usage-ingest keeps the ones the agent's
	// TelemetryPolicy asks for). Nil records nothing. Recording never blocks the stream.
	Decisions *decisionlog.Sink

	// Calls receives one span per A2A send the hook lets through to an agent, which
	// usage-ingest meters as a2a_calls. Nil counts nothing.
	Calls *callspan.Sink

	// Wake resumes a suspended sandbox on the first request for it — see Waker.
	Wake Waker
}

// Waker is asked, on every POST to an agent path, whether the agent's sandbox is suspended
// (spec.sandbox.hibernation=Suspend past its idle deadline). An implementation records the
// request as the agent's resume signal and answers true while the sandbox is not Ready; the
// hook then answers 503 with Retry-After instead of forwarding to a Service with no
// endpoints. Nil never holds anything back.
type Waker interface {
	Wake(ctx context.Context, namespace, name string) bool
}

// TenantResolver is what a PolicyResolver may additionally offer: the agent's tenant, so a
// decision record carries it. Optional — the gateway records without one.
type TenantResolver interface {
	Tenant(ctx context.Context, namespace, name string) string
}

// ExternalResolver is what a PolicyResolver may additionally offer: whether an agent runs off
// the platform (harness.type External), so that nothing the platform tells its own upstreams —
// the session and agent headers — leaves it. Without one every agent is the platform's.
type ExternalResolver interface {
	External(ctx context.Context, namespace, name string) bool
}

// GuardianResolver is what a PolicyResolver may additionally offer: whether an agent's own
// guardian enforces its policy on every model call (a sandboxed agent with a guardian sidecar).
// For such an agent a HOLD is deferred to the guardian, in both directions: the turn starts, and
// its model call waits for the approval inside the task (Agent Runtime Contract 0.3, §3a), where
// the gateway could only refuse the message until someone approved it; and a reply is not blocked
// for what the guardian already held (the model's output) or what the caller sent (a task's
// history echoes the caller's message). Blocks and redactions still apply at the gateway.
type GuardianResolver interface {
	GuardianHolds(ctx context.Context, namespace, name string) bool
}

// recordCall counts one forwarded send toward the agent's a2a_calls.
func (s *Server) recordCall(ctx context.Context, state *streamState, method string) {
	if s.Calls == nil {
		return
	}
	c := callspan.Call{Agent: decisionlog.AgentKey(state.namespace, state.name), Session: state.session, Caller: state.caller.String(), Method: method}
	if tr, ok := s.Resolver.(TenantResolver); ok {
		c.Tenant = tr.Tenant(ctx, state.namespace, state.name)
	}
	s.Calls.Record(c)
}

// recordDecision posts one decision for the stream's agent. verdict.Action BYPASS is not a
// decision and is skipped; every other verdict is recorded with its rule and reason.
func (s *Server) recordDecision(ctx context.Context, state *streamState, dir guardrails.Direction, verdictName, rule, reason string) {
	if s.Decisions == nil || verdictName == string(guardrails.ActionBypass) {
		return
	}
	e := decisionlog.Event{
		Agent: decisionlog.AgentKey(state.namespace, state.name), Session: state.session, Caller: state.caller.String(),
		Source: decisionlog.SourceGateway, Direction: string(dir), Rule: rule, Verdict: verdictName, Reason: reason,
	}
	if tr, ok := s.Resolver.(TenantResolver); ok {
		e.Tenant = tr.Tenant(ctx, state.namespace, state.name)
	}
	s.Decisions.Record(e)
}

// approvalsAPITimeout bounds the ONE HTTP round trip resolveHold makes per HOLD verdict —
// short by design (see ApprovalsAPIURL's own doc: this hook never waits for a human
// decision, only for the operator to respond about the CURRENT state).
const approvalsAPITimeout = 3 * time.Second

func (s *Server) httpClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return &http.Client{Timeout: approvalsAPITimeout}
}

var _ extprocv3.ExternalProcessorServer = (*Server)(nil)

// streamState is per-request-stream context accumulated across ProcessingRequest phases —
// ext_proc's Process RPC is one bidirectional stream per HTTP request/response cycle, so
// this is safe as stream-local (never shared across goroutines/requests).
type streamState struct {
	namespace, name string
	// agentPath is false when the request path didn't match pkg/gateway's AgentPath
	// convention (e.g. an MCP route, or a request agentgateway proxies internally) —
	// nothing for this hook to resolve a ManagedAgent from, so every phase passes through.
	agentPath bool
	// pendingContextID is set when this request's contextId was server-generated (the
	// client didn't supply one) — the A2A spec requires the response to carry it, so
	// Process's response_body phase injects it once the response body is available.
	// Empty whenever the client already supplied a contextId, or session minting is
	// disabled/failed (nothing to inject; the request proceeds either way).
	pendingContextID string
	// session is the AgentSession this request was resolved to (its name), when minted —
	// carried onto the response phase so both legs' decisions name it.
	session string
	// caller is the identity the gateway verified for this request (metadataContext).
	caller Caller
	// external is set for an agent that runs off the platform: the request reaches it without
	// the session and agent headers.
	external bool
}

// Process implements the bidirectional ext_proc stream: request_headers identifies which
// ManagedAgent this request targets (from the ":path" pseudo-header, via pkg/gateway's
// AgentPath convention); request_body resolves/mints this request's AgentSession (see
// session.go) and evaluates it against that agent's resolved GuardrailPolicy;
// response_body injects a server-generated contextId into the reply when one was minted.
// Every other phase (response/request headers already sent, trailers) passes through
// unmodified — see this package's doc for the broader response-side scope boundary.
func (s *Server) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	var state streamState
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		if c, ok := callerFrom(req.GetMetadataContext()); ok {
			state.caller = c
		}
		var resp *extprocv3.ProcessingResponse
		switch r := req.Request.(type) {
		case *extprocv3.ProcessingRequest_RequestHeaders:
			path := headerValue(r.RequestHeaders, ":path")
			state.namespace, state.name, state.agentPath = parseAgentPath(path)
			if er, ok := s.Resolver.(ExternalResolver); ok && state.agentPath {
				state.external = er.External(stream.Context(), state.namespace, state.name)
			}
			resp = continueHeaders()
			if state.agentPath && headerValue(r.RequestHeaders, ":method") == "POST" && !acceptsEventStream(headerValue(r.RequestHeaders, "accept")) {
				// A JSON-RPC call whose reply is one document: have the gateway buffer it so
				// the response phase can scan it. A client asking for text/event-stream keeps
				// the chart's default (unbuffered) so message/stream flows event by event.
				resp = continueHeadersBufferingResponse()
			}
			if s.Wake != nil && state.agentPath && headerValue(r.RequestHeaders, ":method") == "POST" &&
				s.Wake.Wake(stream.Context(), state.namespace, state.name) {
				// The request already did its job: it is the resume signal. Nothing upstream
				// could answer it yet (the Sandbox has no pod), so say so and when to retry.
				resp = resumingResponse()
			}
			if s.Cards != nil && state.agentPath && isCardRequest(headerValue(r.RequestHeaders, ":method"), path) {
				doc, ok, err := s.Cards.Card(stream.Context(), state.namespace, state.name)
				switch {
				case err != nil:
					log.Printf("gatewayextproc: serving AgentCard for %s/%s failed, passing through: %v", state.namespace, state.name, err)
				case ok:
					resp = cardResponse(doc)
				}
			}
			if state.agentPath {
				// A caller's credential is for the gateway, never the agent: the gateway removes
				// the JWT it validated, and anything else a client sent as Authorization stops
				// here. So does every x-agentidp-* header a client sent: those are the platform's
				// to set (the session and agent headers below), never a caller's to forge.
				stripCallerHeaders(resp, r.RequestHeaders)
			}
		case *extprocv3.ProcessingRequest_RequestBody:
			resp = s.handleRequestBody(stream.Context(), &state, r.RequestBody.Body)
		case *extprocv3.ProcessingRequest_ResponseBody:
			resp = s.handleResponseBody(stream.Context(), &state, r.ResponseBody.Body)
		default:
			resp = passthroughFor(req)
		}

		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

// handleRequestBody mints/resolves a session (if configured) and evaluates the resolved
// GuardrailPolicy (if configured) against body, combining both outcomes into one response
// — see this package's fail-open doc for every early-return-to-continue path below.
func (s *Server) handleRequestBody(ctx context.Context, state *streamState, body []byte) *extprocv3.ProcessingResponse {
	if !state.agentPath {
		return continueBody(nil, "", "")
	}

	// sessionHeaderKey stays "" (no header mutation at all) unless mintSession actually
	// resolved a session — passing SessionHeader unconditionally would set the header to
	// an empty value for every request with no session broker configured, a real bug this
	// guard fixes (caught by TestServer_Process_AllowsOnBypass).
	sessionHeaderValue, err := s.mintSession(ctx, state, body)
	if errors.Is(err, ErrOtherCaller) {
		s.recordDecision(ctx, state, guardrails.DirectionRequest, VerdictCallerRefused, "session.caller", err.Error())
		return forbiddenResponse(err.Error())
	}
	state.session = sessionHeaderValue
	// A verdict on a task that waits for an approval is the platform's to record, as the
	// caller's decision: it never reaches the agent (verdict.go).
	if resp, ok := s.answerVerdict(ctx, state, body); ok {
		return resp
	}
	sessionHeaderKey, agentHeaderKey, agentHeaderValue := "", "", ""
	if sessionHeaderValue != "" && !state.external {
		sessionHeaderKey = SessionHeader
		// M5b: the router reads both; the path that carried namespace/name is rewritten
		// away by the HTTPRoute before the request leaves the gateway.
		agentHeaderKey, agentHeaderValue = AgentHeader, state.namespace+"/"+state.name
	}
	// A server-minted contextId goes INTO the request, so the upstream sees and echoes it
	// (ARC §3) and a streamed reply can pass through unbuffered; the response phase still
	// reconciles an upstream that stamps its own id over it (see handleResponseBody).
	var mutated []byte
	if state.pendingContextID != "" {
		if injected := injectRequestContextID(body, state.pendingContextID); !bytes.Equal(injected, body) {
			body, mutated = injected, injected
		}
	}

	// forward lets the (possibly rewritten) request through to the agent, counting a send.
	forward := func(payload []byte) *extprocv3.ProcessingResponse {
		if method, ok := sendMethod(body); ok {
			s.recordCall(ctx, state, method)
		}
		return continueBody(payload, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	}
	if s.Resolver == nil {
		return forward(mutated)
	}
	verdict, evaluated := s.evaluate(ctx, state, guardrails.DirectionRequest, body)
	if !evaluated {
		return forward(mutated)
	}
	payload := verdict.Payload
	if payload == nil {
		payload = mutated // the verdict left the (already injected) body alone
	}

	switch {
	case verdict.Allow():
		s.recordDecision(ctx, state, guardrails.DirectionRequest, string(verdict.Action), verdict.Rule, verdict.Reason)
		return forward(payload)
	case verdict.Hold() && s.guardianHolds(ctx, state):
		s.recordDecision(ctx, state, guardrails.DirectionRequest, "HOLD_DEFERRED", verdict.Rule, verdict.Reason)
		return forward(mutated)
	case verdict.Hold():
		// M18/D15: create-or-check a durable ApprovalRequest and continue ONLY if it's
		// already Approved right now — never wait for a decision (see ApprovalsAPIURL's
		// doc for why ext_proc specifically can't stall a proxied stream). The session (if
		// minted above) is NOT rolled back either way — the attempt genuinely happened.
		if s.resolveHold(ctx, state, verdict) {
			s.recordDecision(ctx, state, guardrails.DirectionRequest, "HOLD_APPROVED", verdict.Rule, verdict.Reason)
			return forward(payload)
		}
		s.recordDecision(ctx, state, guardrails.DirectionRequest, "HOLD_DENIED", verdict.Rule, verdict.Reason)
		return blockResponse(verdict.Reason)
	default: // ActionHijack, ActionKill
		s.recordDecision(ctx, state, guardrails.DirectionRequest, string(verdict.Action), verdict.Rule, verdict.Reason)
		return blockResponse(verdict.Reason)
	}
}

// guardianHolds reports whether the agent's guardian holds its model calls itself.
func (s *Server) guardianHolds(ctx context.Context, state *streamState) bool {
	gr, ok := s.Resolver.(GuardianResolver)
	return ok && gr.GuardianHolds(ctx, state.namespace, state.name)
}

// approvalCreateRequest/approvalResponse mirror internal/controller/approvalsapi.go's own
// wire types exactly (duplicated, not imported — this package has no dependency on
// internal/controller, matching pkg/guardrails/intuticshim's identical duplication for the
// same reason: both must change together).
type approvalCreateRequest struct {
	Namespace string          `json:"namespace"`
	AgentRef  string          `json:"agentRef"`
	Signature string          `json:"signature"`
	Subject   approvalSubject `json:"subject"`
}

type approvalSubject struct {
	Kind        string   `json:"kind"`
	Summary     string   `json:"summary,omitempty"`
	RiskClasses []string `json:"riskClasses,omitempty"`
}

type approvalResponse struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
}

// resolveHold makes ONE bounded create-or-check call against ApprovalsAPIURL for a HOLD
// verdict, deduped by verdict.Rule (same "same category of violation" signature
// intuticshim's own tryDurableHold uses — see that function's doc for why the rule, not the
// request body, is the dedup key). Returns true only when that single call reveals the
// ApprovalRequest is ALREADY Approved (a prior attempt's hold, since resolved by a human) —
// every other outcome (freshly created, still Pending, Denied, Expired, unconfigured, or
// any transport/API error) returns false, matching this hook's pre-M18 fail-closed-on-hold
// disposition exactly when nothing has changed.
func (s *Server) resolveHold(ctx context.Context, state *streamState, verdict guardrails.Verdict) bool {
	if s.ApprovalsAPIURL == "" {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — no ApprovalsAPIURL configured", state.namespace, state.name, verdict.Rule)
		return false
	}

	createBody, err := json.Marshal(approvalCreateRequest{
		Namespace: state.namespace,
		AgentRef:  state.name,
		Signature: verdict.Rule,
		Subject:   approvalSubject{Kind: "ModelCall", Summary: verdict.Reason, RiskClasses: []string{verdict.Rule}},
	})
	if err != nil {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — building approval request: %v", state.namespace, state.name, verdict.Rule, err)
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.ApprovalsAPIURL+"/v1/approvals", bytes.NewReader(createBody))
	if err != nil {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — building approval request: %v", state.namespace, state.name, verdict.Rule, err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient().Do(req)
	if err != nil {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — creating ApprovalRequest: %v", state.namespace, state.name, verdict.Rule, err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — creating ApprovalRequest returned HTTP %d",
			state.namespace, state.name, verdict.Rule, resp.StatusCode)
		return false
	}
	var ar approvalResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — decoding ApprovalRequest response: %v",
			state.namespace, state.name, verdict.Rule, err)
		return false
	}

	if ar.Phase == "Approved" {
		log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) already approved via %s/%s — continuing",
			state.namespace, state.name, verdict.Rule, ar.Namespace, ar.Name)
		return true
	}
	log.Printf("gatewayextproc: %s/%s HOLD (rule=%s) resolved to blocked — ApprovalRequest %s/%s is %s",
		state.namespace, state.name, verdict.Rule, ar.Namespace, ar.Name, orPending(ar.Phase))
	return false
}

func orPending(phase string) string {
	if phase == "" {
		return "Pending"
	}
	return phase
}

// mintSession extracts body's contextId (generating one if the client didn't supply it —
// recording it in state.pendingContextID for handleResponseBody to inject) and resolves
// the governing AgentSession via s.Sessions, returning the header value to propagate
// (empty when session minting is disabled, not an A2A message/send body, or the broker
// itself failed — all fail-open, matching this package's doc: minting a session is an
// observability side effect, never a reason to block or even to skip the guardrail check
// above).
func (s *Server) mintSession(ctx context.Context, state *streamState, body []byte) (string, error) {
	if s.Sessions == nil {
		return "", nil
	}
	if session, ok := scopedTaskSession(body); ok {
		// A task call finds its session through the task id the router scoped; nothing is
		// minted, and the router checks the session belongs to this agent. The caller must be
		// the session's own.
		if err := s.Sessions.CheckCaller(ctx, state.namespace, session, state.caller); errors.Is(err, ErrOtherCaller) {
			return "", err
		} else if err != nil {
			log.Printf("gatewayextproc: checking the caller of session %s/%s failed, continuing: %v", state.namespace, session, err)
		}
		return session, nil
	}
	contextID, isMessageSend := extractContextID(body)
	if !isMessageSend {
		return "", nil
	}
	if contextID == "" {
		contextID = newContextID()
		state.pendingContextID = contextID
	}
	sessionName, err := s.Sessions.EnsureSession(ctx, state.namespace, state.name, contextID, state.caller)
	if errors.Is(err, ErrOtherCaller) {
		return "", err
	}
	if err != nil {
		log.Printf("gatewayextproc: minting session for %s/%s (context %s) failed, continuing without one: %v", state.namespace, state.name, contextID, err)
		return "", nil
	}
	return sessionName, nil
}

// evaluate runs the agent's resolved GuardrailPolicy against body in direction dir. false
// means "no verdict, continue unchanged" — no Resolver, no policy for this agent, or a
// resolve/evaluate error — per this package's fail-open doc.
func (s *Server) evaluate(ctx context.Context, state *streamState, dir guardrails.Direction, body []byte) (guardrails.Verdict, bool) {
	if s.Resolver == nil {
		return guardrails.Verdict{}, false
	}
	provider, cfg, ok, err := s.Resolver.Resolve(ctx, state.namespace, state.name)
	if err != nil {
		log.Printf("gatewayextproc: resolving policy for %s/%s failed, failing open: %v", state.namespace, state.name, err)
		return guardrails.Verdict{}, false
	}
	if !ok {
		return guardrails.Verdict{}, false
	}
	verdict, err := provider.Evaluate(ctx, dir, body, cfg)
	if err != nil {
		log.Printf("gatewayextproc: evaluating %s/%s (%s) failed, failing open: %v", state.namespace, state.name, dir, err)
		return guardrails.Verdict{}, false
	}
	return verdict, true
}

// handleResponseBody is the outbound leg of the gateway's guardrail enforcement, plus the
// session broker's contextId bookkeeping. It runs when the gateway buffered the reply: the
// chart's default is None, and this hook overrides it to Buffered per request for any client
// not reading server-sent events.
//
// contextId first (found live, Aug 2026): some upstream agents (kagent's ADK backend) mint
// their OWN contextId into the response independently of what the request carried. When the
// reply's id differs from the one this hook minted, the AgentSession is re-minted under the
// upstream's id (reconcileSessionContextID) so the client's next turn finds its session;
// otherwise the minted id is injected if the reply lacks one. Best-effort, never blocking.
//
// Then the policy: the reply is evaluated in DirectionResponse. ENHANCE replaces it with the
// redacted payload; HIJACK, KILL and HOLD replace it with a JSON-RPC error carrying the
// request id — a reply cannot wait for an approval, so a hold is a block here — and say why.
func (s *Server) handleResponseBody(ctx context.Context, state *streamState, body []byte) *extprocv3.ProcessingResponse {
	var mutated []byte
	if state.pendingContextID != "" {
		if upstreamID, ok := responseContextID(body); ok && upstreamID != state.pendingContextID {
			s.reconcileSessionContextID(ctx, state, upstreamID)
		} else if injected := injectContextID(body, state.pendingContextID); injected != nil {
			mutated = injected
		}
	}
	current := body
	if mutated != nil {
		current = mutated
	}
	verdict, evaluated := s.evaluate(ctx, state, guardrails.DirectionResponse, current)
	if !evaluated {
		return continueResponseBody(mutated)
	}
	switch {
	case verdict.Allow():
		s.recordDecision(ctx, state, guardrails.DirectionResponse, string(verdict.Action), verdict.Rule, verdict.Reason)
		if verdict.Payload != nil {
			mutated = verdict.Payload
		}
		return continueResponseBody(mutated)
	case verdict.Hold() && s.guardianHolds(ctx, state):
		// The guardian held the model's output before the harness saw it; what else the reply
		// carries (a task's history echoing the caller's own message) is the caller's.
		s.recordDecision(ctx, state, guardrails.DirectionResponse, "HOLD_DEFERRED", verdict.Rule, verdict.Reason)
		return continueResponseBody(mutated)
	default: // ActionHijack, ActionKill, or a hold a reply cannot wait for
		s.recordDecision(ctx, state, guardrails.DirectionResponse, string(verdict.Action), verdict.Rule, verdict.Reason)
		log.Printf("gatewayextproc: response from %s/%s blocked by %s: %s", state.namespace, state.name, verdict.Rule, verdict.Reason)
		return continueResponseBody(jsonRPCErrorBody(body, "response blocked by guardrail policy: "+verdict.Reason))
	}
}

// jsonRPCErrorBody is the JSON-RPC 2.0 error envelope that replaces a blocked reply, keeping
// the original response's id so the client can correlate it.
func jsonRPCErrorBody(original []byte, message string) []byte {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(original, &envelope)
	id := envelope.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32000, "message": message},
	})
	return out
}

// acceptsEventStream reports whether an Accept header asks for server-sent events.
func acceptsEventStream(accept string) bool {
	return strings.Contains(strings.ToLower(accept), "text/event-stream")
}

// reconcileSessionContextID re-mints the AgentSession under upstreamID when handleRequestBody
// had to guess a contextId (the client supplied none) and the upstream agent turned out to
// generate its own, different one — see handleResponseBody's doc. Best-effort: an error here
// only means "no corrected session this pass," never a reason to fail the response.
func (s *Server) reconcileSessionContextID(ctx context.Context, state *streamState, upstreamID string) {
	if s.Sessions == nil {
		return
	}
	if _, err := s.Sessions.EnsureSession(ctx, state.namespace, state.name, upstreamID, state.caller); err != nil {
		log.Printf("gatewayextproc: reconciling session for %s/%s to upstream context %s failed: %v", state.namespace, state.name, upstreamID, err)
	}
}

// AgentPathPrefix must match pkg/gateway.AgentPath's own "/a2a/" prefix exactly — kept as
// an independent constant (not imported) since pkg/gateway pulls in unstructured/K8s
// builder deps this package has no other reason to depend on; both must change together.
const agentPathPrefix = "/a2a/"
