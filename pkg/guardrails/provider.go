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

// Package guardrails defines the GuardrailProvider interface and its registry. The default
// implementation ("intutic") is the first-party "guardian" sidecar shim built in M6 — a
// localhost reverse proxy the agent reaches via ANTHROPIC_BASE_URL/OPENAI_BASE_URL,
// matching the real Intutic project's own integration contract so a later swap to that
// image is a config-only change. "presidio" (PII-only) and "nemo" (prompt-injection-only)
// are registered as complementary/fallback providers; llm-guard is intentionally absent —
// the upstream project is archived and unmaintained as of Aug 2026.
package guardrails

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Action is a guardrail verdict's disposition. Named after Intutic's own action
// primitives so the guardian shim's Verdict values match the real provider's semantics
// exactly (see the package doc).
type Action string

const (
	// ActionBypass allows the request/response through unchanged.
	ActionBypass Action = "BYPASS"
	// ActionEnhance allows the request/response through after modification (e.g. secret
	// redaction).
	ActionEnhance Action = "ENHANCE"
	// ActionHijack replaces the response with a synthetic error/block body.
	ActionHijack Action = "HIJACK"
	// ActionKill terminates the session: this and all further requests are refused.
	ActionKill Action = "KILL"
	// ActionHold suspends the request pending human approval (D15 tri-state, CRD enum
	// value "approve"). HOLD is deliberately NOT one of Allow()'s true cases — see that
	// method's doc: a held request has not been permitted, only deferred. Interim
	// pre-M18 enforcement (no durable ApprovalRequest object yet) resolves an unresolved
	// hold to ActionHijack after a timeout, never to ActionBypass/ActionEnhance — a
	// timeout must never fail open.
	ActionHold Action = "HOLD"
)

// Direction identifies which leg of a request/response pair Evaluate is inspecting.
type Direction string

const (
	DirectionRequest  Direction = "request"
	DirectionResponse Direction = "response"
)

// Verdict is the outcome of one inline guardrail evaluation.
type Verdict struct {
	// Action is the disposition (BYPASS/ENHANCE/HIJACK/KILL).
	Action Action
	// Rule identifies which policy rule produced this verdict (e.g. "dlp.aws-access-key"),
	// for audit/metrics.
	Rule string
	// Payload is the modified body for ENHANCE, or the synthetic body for HIJACK. Empty
	// for BYPASS/KILL.
	Payload []byte
	// Reason is a human-readable explanation, surfaced in conditions/events.
	Reason string
	// Score is an optional confidence/severity score in [0,1], for async classifiers.
	Score float64
}

// Allow reports whether this verdict permits the request/response to proceed (possibly
// modified). Unchanged by the addition of ActionHold (D15): every caller that gates on
// Allow() before this milestone already fails closed on anything that isn't
// BYPASS/ENHANCE, so a HOLD verdict falls through to that same closed path with zero
// call-site changes required — audited empirically (Aug 2026): Verdict.Allow() has no
// production call sites yet (the only real hot-path enforcement, intuticshim.Proxy.
// ServeHTTP, doesn't route through the Provider/Verdict abstraction at all — see that
// type's doc), so there was nothing to retrofit. This method's own correctness is
// guarded directly by TestVerdict_HoldNeverAllowed instead.
func (v Verdict) Allow() bool {
	return v.Action == ActionBypass || v.Action == ActionEnhance
}

// Hold reports whether this verdict is suspended pending human approval.
func (v Verdict) Hold() bool {
	return v.Action == ActionHold
}

// GuardrailConfig is the resolved, provider-native configuration for one ManagedAgent,
// produced by MapPolicy from a GuardrailPolicy.
type GuardrailConfig struct {
	// Raw is the provider-native configuration payload (e.g. guardian's guardian.yaml,
	// rendered by the intutic provider's MapPolicy).
	Raw []byte
}

// Provider implements one GuardrailProvider registry entry (LLD §3's GuardrailProvider
// interface).
type Provider interface {
	// Name returns this provider's registry name.
	Name() string

	// RenderSidecar returns the sidecar container spec to inject for gp, when this
	// provider is sidecar-deployed. Providers that are not sidecar-deployed (e.g. a
	// standalone service like nemo/presidio) may return a zero-value container and rely
	// on a separate Deployment instead.
	RenderSidecar(gp platformv1alpha1.GuardrailPolicy) corev1.Container

	// MapPolicy translates gp into this provider's native configuration format.
	MapPolicy(gp platformv1alpha1.GuardrailPolicy) (GuardrailConfig, error)

	// Evaluate runs one inline, latency-budgeted guardrail check. Implementations must
	// respect ctx's deadline — the operator/guardian caller is responsible for setting a
	// budget matching the NFR targets (p95 < 15ms policy / < 25ms DLP).
	Evaluate(ctx context.Context, dir Direction, payload []byte, cfg GuardrailConfig) (Verdict, error)

	// ProgramEgress applies any network-layer egress configuration this provider owns
	// (e.g. an egress-gateway allowlist) for ma.
	ProgramEgress(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error

	// Health reports this provider's current health, surfaced as the GuardrailReady
	// condition.
	Health() metav1.ConditionStatus
}

// Factory constructs a Provider implementation.
type Factory func() Provider

var registry = map[string]Factory{}

// Register adds a Provider factory under name (a GuardrailPolicy.spec.provider enum
// value). Call from cmd/main.go during startup — never from a package init().
func Register(name string, f Factory) {
	registry[name] = f
}

// Get looks up a registered Provider factory by name.
func Get(name string) (Factory, bool) {
	f, ok := registry[name]
	return f, ok
}

// Names lists every registered provider name, for diagnostics and conformance testing.
func Names() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	return names
}
