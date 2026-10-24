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

// Package harness holds the AGENTIDP_* env var contract every first-party harness image
// (images/harness-echo, and any future catalog wrapper) expects, shared by every adapter
// that launches a harness container — pkg/kagent's BYO Agent deployment and pkg/sandbox's
// SandboxTemplate podTemplate today; more as later milestones add invocation paths. Kept in
// one place so the contract can't drift between adapters.
package harness

// A2A protocol surface every first-party harness image serves on Port (verified empirically
// against a live kagent v0.9.12 install, kind, Aug 2026 — kagent has no published BYO-agent
// protocol doc, so this is the ground truth; promoted here from pkg/kagent/agent_builder.go
// per M15/D14, since it is no longer kagent-specific — see below):
//
//   - GET /.well-known/agent-card.json — a static AgentCard document, also used as this
//     pod's Kubernetes readiness probe (must return 200 once the process is up, independent
//     of whether the model endpoint is reachable). When A2AURLEnvVar is set, the card MUST
//     include a top-level "url" (or "supportedInterfaces[].url") field carrying that exact
//     value — agentgateway's native A2A backend type (see pkg/gateway's doc) fetches this
//     document out-of-band to build its agent-card rewrite and fails the request with
//     "agent card invalid JSON"/"agent card missing URL" otherwise. Harmless to omit when
//     A2AURLEnvVar is unset (no gateway configured for this install).
//   - POST / — a JSON-RPC 2.0 request, method "message/send", params.message.parts[] with
//     kind "text" entries to concatenate as the prompt. Responds with
//     {"jsonrpc":"2.0","id":<echoed>,"result":{"kind":"message","messageId":<uuid>,
//     "parts":[{"kind":"text","text":<reply>}],"role":"agent"}}.
//
// M15/D14 unifies what used to be a real fork here: earlier milestones documented a
// separate "/v1/tasks" contract (see TasksPath) for sandboxed harnesses, reasoning that
// they have no A2A gateway in front of them the way kagent-routed BYO agents do. In
// practice images/harness-echo never implemented that as a distinct handler — its
// http.ServeMux registers only "/.well-known/agent-card.json", "/healthz", "/readyz", and a
// catch-all "/" that answers every other path (including "/v1/tasks") with the same A2A
// JSON-RPC handler, since it only inspects the request body, not the path. So the "fork"
// was a documentation artifact, not two real protocols — every first-party harness has
// always spoken pure A2A. TasksPath is kept defined for one release as the sandboxed path's
// historical endpoint suffix (harness_kagent.go/sandbox_agentsandbox.go's directly-set
// endpoints predate the gateway); ManagedAgent.Status.Endpoint now always resolves to the
// unified gateway URL once agentgateway is enabled (see pkg/gateway.Endpoint), regardless
// of which path this constant continues to document.
const (
	Port        = 8080
	TasksPath   = "/v1/tasks"
	HealthzPath = "/healthz"
	ReadyzPath  = "/readyz"
)

// TurnTimeoutEnvVar is the turn timeout a harness enforces (ARC v0.3 §5): a turn that runs
// longer fails and its subprocesses are stopped. Set from spec.harness.turnTimeoutSeconds, and
// absent when that is unset, which leaves a turn bounded only by its sandbox's lifetime.
const TurnTimeoutEnvVar = "AGENTIDP_TURN_TIMEOUT_SECONDS"

// SessionHeader is the HTTP header the M15 gateway ext-proc hook (pkg/gatewayextproc) sets
// on a harness's INBOUND "POST /" A2A call, carrying the AgentSession this request belongs
// to. M16/D17 adds a second half to the contract every first-party harness image MUST
// implement for per-session cost attribution to work at all: forward this exact header
// (unchanged) onto the harness's own OUTBOUND call to AGENTIDP_MODEL_BASE_URL. Guardian
// (pkg/guardrails/intuticshim) reads it there and injects it into the request body's
// LiteLLM-recognized "metadata.session_id" field before forwarding upstream — guardian has
// no other way to learn which session a model call belongs to, since it only ever sees the
// harness's own separate outbound request, never the gateway's inbound one.
//
// Found live (Aug 2026): this propagation did not exist anywhere until this milestone —
// the gateway minted sessions and injected this header on the inbound request, but nothing
// carried it forward to the model call, so every session's usage was invisible to metering
// despite the AgentSession object existing. Duplicated as a literal string in each harness
// image rather than imported (they are self-contained modules with no dependency on this
// package, matching harness-echo's own AGENTIDP_* env var duplication convention) — the
// exact value ("x-agentidp-session") must match pkg/gatewayextproc.SessionHeader and this
// constant; both are the same value duplicated three ways, not independently chosen.
//
// A harness's own model call is forwarding this header only when the request that
// triggered it actually carried one — the gateway only sets it once agentgateway.enabled
// and a SessionBroker are configured for this install; harmless (nothing to forward) when
// absent, matching A2AURLEnvVar's own "harmless to omit" precedent above.
const SessionHeader = "x-agentidp-session"
