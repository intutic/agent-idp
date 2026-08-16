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

package v1alpha1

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

	// mtls enables mutual TLS between the harness and the guardrail sidecar.
	// +kubebuilder:default=true
	// +optional
	MTLS bool `json:"mtls,omitempty"`
}

// GuardrailDLPSpec configures secret/PII data-loss-prevention scanning.
type GuardrailDLPSpec struct {
	// secrets enables secret-pattern scanning (API keys, private keys, tokens, ...).
	// +kubebuilder:default=true
	// +optional
	Secrets bool `json:"secrets,omitempty"`

	// pii enables PII detection/masking (requires the presidio provider).
	// +kubebuilder:default=false
	// +optional
	PII bool `json:"pii,omitempty"`

	// action taken when a scan matches.
	// +kubebuilder:validation:Enum=redact;block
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
	// +optional
	MaxUSDPerRun *resource.Quantity `json:"maxUSDPerRun,omitempty"`

	// action taken when a threshold is exceeded.
	// +kubebuilder:validation:Enum=block;kill
	// +kubebuilder:default=kill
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
	// otel enables OpenTelemetry span emission per guardrail verdict.
	// +kubebuilder:default=true
	// +optional
	OTel bool `json:"otel,omitempty"`
}

// GuardrailPolicySpec defines the desired state of GuardrailPolicy — a reusable guardrail
// configuration referenced by ManagedAgent.spec.guardrails.policyRef.
type GuardrailPolicySpec struct {
	// provider selects the GuardrailProvider implementation. "intutic" is the default
	// first-party guardian shim; "presidio" and "nemo" are registered as fallback/
	// complementary providers (PII-only and prompt-injection-only, respectively — neither
	// implements secret DLP or loop-burn circuit breaking).
	// +kubebuilder:validation:Enum=intutic;presidio;nemo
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

	// promptInjection configures prompt-injection defense.
	// +optional
	PromptInjection GuardrailPromptInjectionSpec `json:"promptInjection,omitempty"`

	// audit configures audit-trail emission.
	// +optional
	Audit GuardrailAuditSpec `json:"audit,omitempty"`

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
