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

// ApprovalRequestStatus.phase values — exported so internal/controller's
// ApprovalRequestReconciler (which computes phase) and internal/webhook/v1beta1's
// status-subresource validator (which reads it, never writes it) share one source of
// truth.
const (
	ApprovalPhasePending  = "Pending"
	ApprovalPhaseApproved = "Approved"
	ApprovalPhaseDenied   = "Denied"
	ApprovalPhaseExpired  = "Expired"
)

// ApprovalSubject describes what a hold is asking a human to approve — the M18/D15 durable
// counterpart to the M14 interim hold's bare "rule"/"reason" strings.
type ApprovalSubject struct {
	// kind classifies the thing being approved. workflowRef/step apply only to
	// WorkflowStep; tool/estimatedUSD apply only to ToolCall (ModelCall carries neither —
	// see M24's future cost-velocity work for why a bare high-cost model call might one day
	// need its own gate).
	// +kubebuilder:validation:Enum=ToolCall;WorkflowStep;ModelCall
	// +required
	Kind string `json:"kind"`

	// tool names the tool call being approved, for kind=ToolCall.
	// +optional
	Tool string `json:"tool,omitempty"`

	// estimatedUSD is this request's estimated cost, when known.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	EstimatedUSD *resource.Quantity `json:"estimatedUSD,omitempty"`

	// workflowRef names the AgentWorkflow this step belongs to, for kind=WorkflowStep.
	// +optional
	WorkflowRef string `json:"workflowRef,omitempty"`

	// step names the workflow step being approved, for kind=WorkflowStep.
	// +optional
	Step string `json:"step,omitempty"`

	// riskClasses are the freeform risk classifications the creator (guardian or the
	// gateway ext-proc hook) attached to this hold — matched against
	// ApprovalPolicy.spec.match.riskClasses when the operator's /v1/approvals endpoint
	// resolves which policy governs this request, and kept here afterward purely for
	// audit/display (an approver deciding via `kubectl` can see why this was held).
	// +optional
	RiskClasses []string `json:"riskClasses,omitempty"`

	// summary is a short human-readable description of what's being approved (e.g. the
	// tool call's own arguments, truncated) — shown to an approver deciding via `kubectl`.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Summary string `json:"summary,omitempty"`
}

// ApprovalRequestSpec defines the desired state of ApprovalRequest — a durable, immutable
// record of one held request, created by the operator's own /v1/approvals HTTP endpoint on
// behalf of guardian or the gateway ext-proc hook (neither holds a kubeconfig — see D15).
// Immutable in full: an ApprovalRequest's identity/subject never changes after creation,
// only its status (decisions, phase) evolves.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type ApprovalRequestSpec struct {
	// policyRef names the ApprovalPolicy (in this same namespace) that matched and created
	// this request.
	// +required
	PolicyRef string `json:"policyRef"`

	// agentRef names the ManagedAgent (in this same namespace) the held request belongs to.
	// +required
	AgentRef string `json:"agentRef"`

	// subject describes what's being approved.
	// +required
	Subject ApprovalSubject `json:"subject"`

	// expiresAt is when this request fails closed to Expired if it's still Pending — the
	// controller schedules a RequeueAfter exactly at this time (see
	// ApprovalRequestReconciler's doc) rather than polling.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// ApprovalDecision records one approve/deny vote — append-only once written (a
// status-subresource validating webhook, internal/webhook/v1beta1/
// approvalrequest_webhook.go, enforces both the append-only property and that By always
// matches the authenticated admission request's own username, never client-supplied trust —
// the Kargo-style pattern D15 borrows: approving is an RBAC-gated status.decisions patch,
// never a kubeconfig'd write from guardian/gateway themselves).
type ApprovalDecision struct {
	// by is the approving/denying identity — pinned to the admission request's own
	// authenticated username by the status-subresource webhook; a client cannot set this to
	// impersonate another user.
	// +required
	By string `json:"by"`

	// verdict is this decision's outcome.
	// +kubebuilder:validation:Enum=Approve;Deny
	// +required
	Verdict string `json:"verdict"`

	// decidedAt is when this decision was recorded.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	DecidedAt metav1.Time `json:"decidedAt"`

	// comment optionally explains the decision.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Comment string `json:"comment,omitempty"`
}

// ApprovalRequestStatus defines the observed state of ApprovalRequest.
type ApprovalRequestStatus struct {
	// phase is this request's current lifecycle state. Computed by
	// ApprovalRequestReconciler from decisions vs the resolved ApprovalPolicy's
	// minApprovals — an approver's own status.decisions patch never sets this directly (the
	// status-subresource webhook denies any phase change from an identity other than the
	// controller's own ServiceAccount).
	// +kubebuilder:validation:Enum=Pending;Approved;Denied;Expired
	// +optional
	Phase string `json:"phase,omitempty"`

	// decisions records every approve/deny vote cast so far, append-only.
	// +listType=map
	// +listMapKey=by
	// +optional
	Decisions []ApprovalDecision `json:"decisions,omitempty"`

	// conditions represent the current state of the ApprovalRequest resource.
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.lastTransitionTime > timestamp(0))",message="lastTransitionTime must be an RFC 3339 time"
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef`
// +kubebuilder:printcolumn:name="Subject",type=string,JSONPath=`.spec.subject.kind`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.spec.expiresAt`

// ApprovalRequest is the Schema for the approvalrequests API
type ApprovalRequest struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ApprovalRequest
	// +required
	Spec ApprovalRequestSpec `json:"spec"`

	// status defines the observed state of ApprovalRequest
	// +optional
	Status ApprovalRequestStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ApprovalRequestList contains a list of ApprovalRequest
type ApprovalRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ApprovalRequest `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ApprovalRequest{}, &ApprovalRequestList{})
		return nil
	})
}
