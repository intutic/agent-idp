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

// ApprovalMatch selects which held requests this ApprovalPolicy governs — the guardian/
// gateway ext-proc hold path (M18) resolves a HOLD verdict to whichever ApprovalPolicy in
// the agent's namespace first matches, evaluated in this struct's own field order
// (toolPatterns, then usdThreshold, then riskClasses, then agentSelector; see
// internal/controller/approvalpolicy_match.go's match-evaluation doc for the exact
// semantics — any ONE criterion matching is enough, they're OR'd, not AND'd).
//
// +kubebuilder:validation:XValidation:rule="size(self.toolPatterns) > 0 || has(self.usdThreshold) || size(self.riskClasses) > 0 || has(self.agentSelector)",message="match requires at least one of toolPatterns, usdThreshold, riskClasses, agentSelector"
type ApprovalMatch struct {
	// toolPatterns are glob patterns (see pkg/find-style matching used elsewhere in this
	// codebase) matched against a held request's subject.tool.
	// +optional
	ToolPatterns []string `json:"toolPatterns,omitempty"`

	// usdThreshold matches a held request whose subject.estimatedUSD is greater than or
	// equal to this value. A request with no estimatedUSD never matches this criterion.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	USDThreshold *resource.Quantity `json:"usdThreshold,omitempty"`

	// riskClasses matches a held request carrying one of these freeform risk
	// classifications (the caller-supplied strings guardian/gateway attach to a hold, e.g.
	// "high", "pii" — this milestone does not define a fixed taxonomy).
	// +optional
	RiskClasses []string `json:"riskClasses,omitempty"`

	// agentSelector matches held requests from a ManagedAgent whose labels satisfy this
	// selector.
	// +optional
	AgentSelector *metav1.LabelSelector `json:"agentSelector,omitempty"`
}

// ApprovalPolicySpec defines the desired state of ApprovalPolicy — the M18/D15 durable
// human-approval gate. Namespaced (a tenant-workspace concern, matching GuardrailPolicy/
// TelemetryPolicy's own namespaced-policy convention) rather than cluster-scoped.
type ApprovalPolicySpec struct {
	// match selects which held requests this policy governs.
	// +required
	Match ApprovalMatch `json:"match"`

	// minApprovals is how many distinct Approve decisions an ApprovalRequest needs before
	// the controller flips its phase to Approved.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MinApprovals *int32 `json:"minApprovals,omitempty"`

	// ttlSeconds bounds how long an ApprovalRequest this policy creates stays Pending
	// before the controller expires it (fail-closed — see ApprovalRequestReconciler's doc).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3600
	// +optional
	TTLSeconds *int32 `json:"ttlSeconds,omitempty"`
}

// ApprovalPolicyStatus defines the observed state of ApprovalPolicy.
type ApprovalPolicyStatus struct {
	// conditions represent the current state of the ApprovalPolicy resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="MinApprovals",type=integer,JSONPath=`.spec.minApprovals`
// +kubebuilder:printcolumn:name="TTLSeconds",type=integer,JSONPath=`.spec.ttlSeconds`

// ApprovalPolicy is the Schema for the approvalpolicies API
type ApprovalPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ApprovalPolicy
	// +required
	Spec ApprovalPolicySpec `json:"spec"`

	// status defines the observed state of ApprovalPolicy
	// +optional
	Status ApprovalPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ApprovalPolicyList contains a list of ApprovalPolicy
type ApprovalPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ApprovalPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ApprovalPolicy{}, &ApprovalPolicyList{})
		return nil
	})
}
