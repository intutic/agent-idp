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

// ProviderPolicySpec defines a per-tenant provider + jurisdiction allowlist, enforced
// fail-closed at admission (the ManagedAgent/ModelRoute validating webhook) and re-checked
// at runtime by the provider router.
//
// The CEL rule below encodes the core China-risk distinction from the design doc: a tenant
// may self-host Qwen/DeepSeek/... *weights* (via ModelArtifact/ModelPool) even when the PRC
// jurisdiction is denied, but may not list a PRC-hosted *provider* under a PRC denial — that
// would send prompt/response data to a PRC-hosted API, which is the actual exposure.
//
// MaxItems bounds on both allowedProviders and deniedJurisdictions are mandatory, not
// cosmetic: the CEL cost estimator evaluates worst-case cardinality for the nested
// `exists()` below, and an unbounded list causes the CRD itself to be rejected at install
// time with a cost-budget error. Keep PRCProviders (common_types.go) in sync with the
// literal list in the rule — a unit test enforces this.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.deniedJurisdictions) && ('PRC' in self.deniedJurisdictions) && (['deepseek','qwen','glm','kimi','minimax','doubao','ernie','hunyuan','stepfun','yi','spark'].exists(p, p in self.allowedProviders)))",message="PRC-hosted providers cannot be in allowedProviders when PRC jurisdiction is denied (self-host their open weights via ModelPool/ModelArtifact instead)"
type ProviderPolicySpec struct {
	// allowedProviders lists the provider identifiers this policy permits.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Enum=openai;anthropic;google;bedrock;azure-openai;mistral;cohere;xai;openrouter;together;fireworks;groq;deepinfra;novita;hyperbolic;self-hosted;deepseek;qwen;glm;kimi;minimax;doubao;ernie;hunyuan;stepfun;yi;spark
	// +required
	AllowedProviders []string `json:"allowedProviders"`

	// deniedJurisdictions lists jurisdictions whose *hosted API* endpoints are denied.
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:Enum=PRC;RU;US;EU
	// +optional
	DeniedJurisdictions []string `json:"deniedJurisdictions,omitempty"`

	// dataResidency constrains where this tenant's data may be processed.
	// +kubebuilder:validation:Enum=any;US;EU;in-cluster
	// +optional
	DataResidency string `json:"dataResidency,omitempty"`

	// maxUSDPerDay caps aggregate provider spend per day for tenants under this policy.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MaxUSDPerDay *resource.Quantity `json:"maxUSDPerDay,omitempty"`

	// fallbackChain orders providers to fall back through on rate-limit/outage/budget
	// events, subject to the same allow/deny constraints as allowedProviders.
	// +optional
	FallbackChain []string `json:"fallbackChain,omitempty"`
}

// ProviderPolicyStatus defines the observed state of ProviderPolicy.
type ProviderPolicyStatus struct {
	// conditions represent the current state of the ProviderPolicy resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=pp
// +kubebuilder:printcolumn:name="Allowed",type=string,JSONPath=`.spec.allowedProviders`
// +kubebuilder:printcolumn:name="DeniedJuris",type=string,JSONPath=`.spec.deniedJurisdictions`
// +kubebuilder:printcolumn:name="MaxUSD/day",type=string,JSONPath=`.spec.maxUSDPerDay`

// ProviderPolicy is the Schema for the providerpolicies API
type ProviderPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ProviderPolicy
	// +required
	Spec ProviderPolicySpec `json:"spec"`

	// status defines the observed state of ProviderPolicy
	// +optional
	Status ProviderPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ProviderPolicyList contains a list of ProviderPolicy
type ProviderPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ProviderPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ProviderPolicy{}, &ProviderPolicyList{})
		return nil
	})
}
