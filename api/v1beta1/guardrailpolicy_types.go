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

package v1beta1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GuardrailInterceptSpec configures how guardrail enforcement is placed in the request
// path. Sidecar is the only mode implemented in the MVP guardian shim (a localhost reverse
// proxy the agent reaches via ANTHROPIC_BASE_URL/OPENAI_BASE_URL, matching Intutic's own
// integration contract so a later swap to the real Intutic image is a config-only change).
type GuardrailInterceptSpec struct {
	// mode selects the interception placement.
	// +kubebuilder:validation:Enum=sidecar
	// +kubebuilder:default=sidecar
	// +optional
	Mode string `json:"mode,omitempty"`

	// mtls enables mutual TLS between the harness and the guardrail sidecar. A pointer for
	// the same reason as dlp.secrets: an omitempty bool defaulting to true cannot be set to
	// false by a typed client. nil means true.
	// +kubebuilder:default=true
	// +optional
	MTLS *bool `json:"mtls,omitempty"`
}

// GuardrailDLPSpec configures secret/PII data-loss-prevention scanning.
type GuardrailDLPSpec struct {
	// secrets enables secret-pattern scanning (API keys, private keys, tokens, ...).
	// A pointer so an explicit false survives typed-client round trips: with a plain bool,
	// omitempty drops the field on write and structural defaulting sets it back to true, so
	// scanning could not be turned off through a typed client and any read-modify-write of a
	// policy that had secrets: false silently re-enabled it (found live in envtest, M22).
	// nil means true.
	// +kubebuilder:default=true
	// +optional
	Secrets *bool `json:"secrets,omitempty"`

	// pii enables PII detection/masking (requires the presidio provider).
	// +kubebuilder:default=false
	// +optional
	PII bool `json:"pii,omitempty"`

	// action taken when a scan matches. "approve" holds the request for human approval
	// (D15 tri-state) instead of an automatic redact/block — see Verdict.Hold() in
	// pkg/guardrails/provider.go for the enforcement-side semantics.
	// +kubebuilder:validation:Enum=redact;block;approve
	// +kubebuilder:default=redact
	// +optional
	Action string `json:"action,omitempty"`
}

// GuardrailEgressSpec configures the tool-call egress allowlist enforced by the egress
// gateway.
type GuardrailEgressSpec struct {
	// allow lists permitted FQDN patterns.
	// +optional
	Allow []string `json:"allow,omitempty"`

	// defaultPolicy is applied to requests not matched by allow.
	// +kubebuilder:validation:Enum=deny;allow
	// +kubebuilder:default=deny
	// +optional
	DefaultPolicy string `json:"defaultPolicy,omitempty"`
}

// GuardrailLoopBurnSpec configures the cost/loop circuit breaker.
type GuardrailLoopBurnSpec struct {
	// maxToolCallsPerMin bounds the request rate before the circuit breaker acts.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxToolCallsPerMin int32 `json:"maxToolCallsPerMin,omitempty"`

	// maxUSDPerRun bounds estimated spend for a single session before the circuit
	// breaker acts.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MaxUSDPerRun *resource.Quantity `json:"maxUSDPerRun,omitempty"`

	// action taken when a threshold is exceeded. "approve" holds the offending call for
	// human approval (D15 tri-state) instead of an automatic block/kill.
	// +kubebuilder:validation:Enum=block;kill;approve
	// +kubebuilder:default=kill
	// +optional
	Action string `json:"action,omitempty"`
}

// GuardrailCircuitBreakerSpec configures an aggregate error-rate circuit breaker —
// distinct from GuardrailLoopBurnSpec's call-rate/spend breaker: this trips on the
// *proportion* of forwarded calls that came back as errors within a rolling window,
// independent of how many calls that is or what they cost. "approve" is deliberately
// excluded from the action enum: an aggregate error-rate trip spans many calls, so there
// is no single request a human could meaningfully approve — only block or kill apply.
type GuardrailCircuitBreakerSpec struct {
	// errorRatePercent is the error-rate threshold (0-100) that trips the breaker once
	// windowSeconds have elapsed and at least the enforcement-side minimum sample count
	// has been observed.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	ErrorRatePercent int32 `json:"errorRatePercent,omitempty"`

	// windowSeconds is the rolling window over which errorRatePercent is evaluated.
	// +kubebuilder:default=60
	// +optional
	WindowSeconds int32 `json:"windowSeconds,omitempty"`

	// cooldownSeconds is how long a block-mode trip withholds traffic before probing
	// again. Ignored in kill mode, which latches permanently (matches loopBurn's kill
	// semantics).
	// +kubebuilder:default=300
	// +optional
	CooldownSeconds int32 `json:"cooldownSeconds,omitempty"`

	// action taken when the breaker trips.
	// +kubebuilder:validation:Enum=block;kill
	// +kubebuilder:default=block
	// +optional
	Action string `json:"action,omitempty"`
}

// GuardrailPromptInjectionSpec configures prompt-injection defense.
type GuardrailPromptInjectionSpec struct {
	// enabled turns on prompt-injection scanning (requires the nemo provider).
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

// GuardrailAuditSpec configures audit-trail emission for guardrail verdicts.
type GuardrailAuditSpec struct {
	// otel enables OpenTelemetry span emission per guardrail verdict. A pointer for the same
	// reason as dlp.secrets: an omitempty bool defaulting to true cannot be set to false by a
	// typed client. nil means true.
	// +kubebuilder:default=true
	// +optional
	OTel *bool `json:"otel,omitempty"`
}

// GuardrailIntuticSpec configures provider intutic-proxy (docs/guides/intutic.md).
type GuardrailIntuticSpec struct {
	// sopsConfigMapRef names a ConfigMap in the policy's namespace whose keys are SOP files
	// (<name>.md, Intutic's format: the front matter's keys, deny_tools and the rest, are
	// enforced; the Markdown below it is added to the agent's system prompt). The proxy reads
	// them when it starts and is restarted in place when they change. Unset, it runs with no
	// SOP: its DLP and detectors still apply.
	// +optional
	SOPsConfigMapRef string `json:"sopsConfigMapRef,omitempty"`

	// toolGates runs Intutic's tool-call gates in the agent's sandbox, on the same SOPs: the
	// harness asks them before each call to a platform tool, and a call they refuse answers as a
	// tool's own error does. A review_before: or closed_lanes: call is held for approval as an
	// ApprovalRequest (kind ToolCall, the gate's rule its risk class), and once a person approves
	// it the identical call runs. The gates enforce scope_paths, allow_commands, requires_before on test outcomes,
	// plan_approval and decide: rules besides; the proxy enforces the rest of an SOP's keys. They
	// govern an agent whose model calls the proxy cannot see too (a vendor-hosted model's). Needs
	// a sandboxed agent whose harness class declares
	// capabilities.toolGates.
	// +optional
	ToolGates bool `json:"toolGates,omitempty"`
}

// GuardrailPolicySpec defines the desired state of GuardrailPolicy — a reusable guardrail
// configuration referenced by ManagedAgent.spec.guardrails.policyRef.
// +kubebuilder:validation:XValidation:rule="!has(self.intutic) || self.provider == 'intutic-proxy'",message="intutic configures provider intutic-proxy only"
type GuardrailPolicySpec struct {
	// provider selects the GuardrailProvider implementation. "intutic" is the default
	// first-party guardian shim; "intutic-proxy" is the guardian with Intutic's own proxy
	// (github.com/intutic/intutic) beside it, every model call passing through both (intutic
	// below); "presidio" and "nemo" are registered as fallback/complementary providers
	// (PII-only and prompt-injection-only, respectively — neither implements secret DLP or
	// loop-burn circuit breaking).
	// +kubebuilder:validation:Enum=intutic;intutic-proxy;presidio;nemo
	// +kubebuilder:default=intutic
	// +optional
	Provider string `json:"provider,omitempty"`

	// mode selects whether checks run inline (blocking, within the latency budget) or
	// async (off the OTel stream, for non-blocking classification/scoring).
	// +kubebuilder:validation:Enum=inline;async
	// +kubebuilder:default=inline
	// +optional
	Mode string `json:"mode,omitempty"`

	// intercept configures how enforcement is placed in the request path.
	// +optional
	Intercept GuardrailInterceptSpec `json:"intercept,omitempty"`

	// dlp configures secret/PII data-loss-prevention scanning.
	// +optional
	DLP GuardrailDLPSpec `json:"dlp,omitempty"`

	// egress configures the tool-call egress allowlist.
	// +optional
	Egress GuardrailEgressSpec `json:"egress,omitempty"`

	// loopBurn configures the cost/loop circuit breaker.
	// +optional
	LoopBurn GuardrailLoopBurnSpec `json:"loopBurn,omitempty"`

	// circuitBreaker configures the aggregate error-rate circuit breaker.
	// +optional
	CircuitBreaker GuardrailCircuitBreakerSpec `json:"circuitBreaker,omitempty"`

	// promptInjection configures prompt-injection defense.
	// +optional
	PromptInjection GuardrailPromptInjectionSpec `json:"promptInjection,omitempty"`

	// audit configures audit-trail emission.
	// +optional
	Audit GuardrailAuditSpec `json:"audit,omitempty"`

	// intutic configures provider intutic-proxy: the SOPs Intutic's proxy enforces.
	// +optional
	Intutic *GuardrailIntuticSpec `json:"intutic,omitempty"`

	// providerConfig carries opaque, provider-specific configuration not modeled above.
	// +optional
	ProviderConfig map[string]string `json:"providerConfig,omitempty"`
}

// GuardrailPolicyStatus defines the observed state of GuardrailPolicy.
type GuardrailPolicyStatus struct {
	// conditions represent the current state of the GuardrailPolicy resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`

// GuardrailPolicy is the Schema for the guardrailpolicies API
type GuardrailPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of GuardrailPolicy
	// +required
	Spec GuardrailPolicySpec `json:"spec"`

	// status defines the observed state of GuardrailPolicy
	// +optional
	Status GuardrailPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// GuardrailPolicyList contains a list of GuardrailPolicy
type GuardrailPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []GuardrailPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &GuardrailPolicy{}, &GuardrailPolicyList{})
		return nil
	})
}
