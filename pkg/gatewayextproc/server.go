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
// Aug 2026) — calling pkg/guardrails with M14's fully-mapped config. It closes a real,
// pre-existing readiness-map gap: guardian (pkg/guardrails/intuticshim) only ever gets
// injected into the per-agent cold-start sandboxed pod path (see
// SandboxReconciler.reconcileGuardian's doc) — kagent-routed agents and shared-warm-pool
// sandboxed agents get NO guardrail enforcement at all today (GuardrailReady=Unknown/
// KagentRoutedGuardrailNotImplemented or SharedWarmPoolGuardrailNotImplemented). This
// package sits in the gateway's request path instead, protecting exactly those agents —
// and, as a side effect of running at the gateway rather than per-agent, uniformly covers
// every harness type without per-pod injection.
//
// Scope boundary (deliberate, not an oversight): this hook inspects the INBOUND
// message/send request body (the prompt/task text arriving at an agent), not an agent's
// own outbound model calls the way guardian's sidecar does — a different, complementary
// protection point, not a replacement. Response-side scanning is not implemented.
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
	"io"
	"log"
	"net/http"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/intutic/agent-idp/pkg/guardrails"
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

		var resp *extprocv3.ProcessingResponse
		switch r := req.Request.(type) {
		case *extprocv3.ProcessingRequest_RequestHeaders:
			path := headerValue(r.RequestHeaders, ":path")
			state.namespace, state.name, state.agentPath = parseAgentPath(path)
			resp = continueHeaders()
			if s.Cards != nil && state.agentPath && isCardRequest(headerValue(r.RequestHeaders, ":method"), path) {
				doc, ok, err := s.Cards.Card(stream.Context(), state.namespace, state.name)
				switch {
				case err != nil:
					log.Printf("gatewayextproc: serving AgentCard for %s/%s failed, passing through: %v", state.namespace, state.name, err)
				case ok:
					resp = cardResponse(doc)
				}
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
	sessionHeaderValue := s.mintSession(ctx, state, body)
	sessionHeaderKey, agentHeaderKey, agentHeaderValue := "", "", ""
	if sessionHeaderValue != "" {
		sessionHeaderKey = SessionHeader
		// M5b: the router reads both; the path that carried namespace/name is rewritten
		// away by the HTTPRoute before the request leaves the gateway.
		agentHeaderKey, agentHeaderValue = AgentHeader, state.namespace+"/"+state.name
	}
	// A server-minted contextId goes INTO the request, so the upstream sees and echoes it
	// (ARC §3) and a streamed reply can pass through unbuffered; the response-phase injection
	// remains only for kagent 0.10.x's ADK, which stamps its own id (see handleResponseBody).
	var mutated []byte
	if state.pendingContextID != "" {
		if injected := injectRequestContextID(body, state.pendingContextID); !bytes.Equal(injected, body) {
			body, mutated = injected, injected
		}
	}

	if s.Resolver == nil {
		return continueBody(mutated, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	}
	provider, cfg, ok, err := s.Resolver.Resolve(ctx, state.namespace, state.name)
	if err != nil {
		log.Printf("gatewayextproc: resolving policy for %s/%s failed, failing open: %v", state.namespace, state.name, err)
		return continueBody(mutated, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	}
	if !ok {
		return continueBody(mutated, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	}

	verdict, err := provider.Evaluate(ctx, guardrails.DirectionRequest, body, cfg)
	if err != nil {
		log.Printf("gatewayextproc: evaluating %s/%s failed, failing open: %v", state.namespace, state.name, err)
		return continueBody(mutated, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	}
	payload := verdict.Payload
	if payload == nil {
		payload = mutated // the verdict left the (already injected) body alone
	}

	switch {
	case verdict.Allow():
		return continueBody(payload, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
	case verdict.Hold():
		// M18/D15: create-or-check a durable ApprovalRequest and continue ONLY if it's
		// already Approved right now — never wait for a decision (see ApprovalsAPIURL's
		// doc for why ext_proc specifically can't stall a proxied stream). The session (if
		// minted above) is NOT rolled back either way — the attempt genuinely happened.
		if s.resolveHold(ctx, state, verdict) {
			return continueBody(payload, sessionHeaderKey, sessionHeaderValue, agentHeaderKey, agentHeaderValue)
		}
		return blockResponse(verdict.Reason)
	default: // ActionHijack, ActionKill
		return blockResponse(verdict.Reason)
	}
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
func (s *Server) mintSession(ctx context.Context, state *streamState, body []byte) string {
	if s.Sessions == nil {
		return ""
	}
	contextID, isMessageSend := extractContextID(body)
	if !isMessageSend {
		return ""
	}
	if contextID == "" {
		contextID = newContextID()
		state.pendingContextID = contextID
	}
	sessionName, err := s.Sessions.EnsureSession(ctx, state.namespace, state.name, contextID)
	if err != nil {
		log.Printf("gatewayextproc: minting session for %s/%s (context %s) failed, continuing without one: %v", state.namespace, state.name, contextID, err)
		return ""
	}
	return sessionName
}

// handleResponseBody injects state's pending server-generated contextId into the A2A
// response, when one was minted for this request and the response doesn't already carry
// its own — see session.go's injectContextID doc for the best-effort, never-block-on-
// failure contract.
//
// Found live (Aug 2026): some upstream agents (kagent's ADK backend, confirmed against a
// live Declarative agent) mint their OWN contextId into the response independently of
// whether the request supplied one — unlike images/harness-echo/harness-claudecode, which
// only ever carry whatever this hook itself injects. When that happens, the AgentSession
// already minted under this hook's own guessed ID (in handleRequestBody) is the WRONG key:
// the client will echo back the upstream's real ID on the next turn, not ours, orphaning
// the guessed session and breaking continuity. reconcileSessionContextID re-mints under the
// upstream's real ID when the two diverge — best-effort, matching this package's fail-open
// doc: minting is a pure observability side effect, never worth blocking the response over.
func (s *Server) handleResponseBody(ctx context.Context, state *streamState, body []byte) *extprocv3.ProcessingResponse {
	if state.pendingContextID == "" {
		return continueResponseBody(nil)
	}
	if upstreamID, ok := responseContextID(body); ok && upstreamID != state.pendingContextID {
		s.reconcileSessionContextID(ctx, state, upstreamID)
		return continueResponseBody(nil)
	}
	return continueResponseBody(injectContextID(body, state.pendingContextID))
}

// reconcileSessionContextID re-mints the AgentSession under upstreamID when handleRequestBody
// had to guess a contextId (the client supplied none) and the upstream agent turned out to
// generate its own, different one — see handleResponseBody's doc. Best-effort: an error here
// only means "no corrected session this pass," never a reason to fail the response.
func (s *Server) reconcileSessionContextID(ctx context.Context, state *streamState, upstreamID string) {
	if s.Sessions == nil {
		return
	}
	if _, err := s.Sessions.EnsureSession(ctx, state.namespace, state.name, upstreamID); err != nil {
		log.Printf("gatewayextproc: reconciling session for %s/%s to upstream context %s failed: %v", state.namespace, state.name, upstreamID, err)
	}
}

// AgentPathPrefix must match pkg/gateway.AgentPath's own "/a2a/" prefix exactly — kept as
// an independent constant (not imported) since pkg/gateway pulls in unstructured/K8s
// builder deps this package has no other reason to depend on; both must change together.
const agentPathPrefix = "/a2a/"
