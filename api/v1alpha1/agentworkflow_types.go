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

// AgentWorkflowApprovalGate holds a workflow step for a human decision before it runs —
// compiles to an Argo `suspend` DAG node the step's own task depends on (see
// pkg/agentworkflow's compiler doc). Creates an ApprovalRequest with
// subject.kind=WorkflowStep when the controller observes the suspend node running.
type AgentWorkflowApprovalGate struct {
	// policyRef names the ApprovalPolicy (in this namespace) governing this gate's
	// ApprovalRequest.
	// +required
	PolicyRef string `json:"policyRef"`
}

// AgentWorkflowStep is one node in the workflow's DAG.
type AgentWorkflowStep struct {
	// name identifies this step — referenced by other steps' dependencies and input
	// templates ({{steps.<name>.output}}).
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`

	// agentRef names the ManagedAgent (in this namespace) this step invokes.
	// +required
	AgentRef string `json:"agentRef"`

	// dependencies lists step names that must complete before this step starts. Every
	// entry must name another step in this same spec.steps list — a validating webhook
	// (Kahn's algorithm, since CEL cannot topo-sort) additionally rejects a dependency
	// graph containing a cycle; the CEL rule on AgentWorkflowSpec only catches a DANGLING
	// reference (a name not present in steps at all), not a cyclic one.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Dependencies []string `json:"dependencies,omitempty"`

	// input is this step's prompt/task text sent to agentRef, as a template: the literal
	// substring "{{steps.<name>.output}}" is replaced with the named prior step's own
	// output before compilation — see pkg/agentworkflow's placeholder-substitution doc.
	// +kubebuilder:validation:MaxLength=8192
	// +required
	Input string `json:"input"`

	// approvalGate, when set, holds this step for a human decision before it runs.
	// +optional
	ApprovalGate *AgentWorkflowApprovalGate `json:"approvalGate,omitempty"`

	// timeoutSeconds bounds how long this step's own agent invocation may run before it's
	// considered failed.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=300
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
}

// AgentWorkflowSpec defines the desired state of AgentWorkflow — a multi-step agent
// pipeline compiled to a real Argo Workflow DAG (M19), one first-party a2acaller pod per
// step driving that step's own A2A `message/send` call against the gateway.
//
// The XValidation rule below only catches a DANGLING dependency (a name not present in
// steps at all) — CEL cannot topo-sort, so a genuine CYCLE (e.g. two steps each depending
// on the other) passes this rule and is caught instead by a validating webhook running
// Kahn's algorithm (internal/webhook/v1alpha1/agentworkflow_webhook.go). MaxItems=50 on
// steps and MaxItems=16 on each step's own dependencies bound this rule's nested-exists
// cardinality (50*16*50 = 40000 worst case) within the CEL cost estimator's budget — found
// live building M12e's own bounded-list precedent (see ProviderPolicySpec's doc for the
// identical concern).
//
// +kubebuilder:validation:XValidation:rule="self.steps.all(s, !has(s.dependencies) || s.dependencies.all(d, self.steps.exists(fellow, fellow.name == d)))",message="every step dependency must name another step in this same workflow"
type AgentWorkflowSpec struct {
	// steps is this workflow's DAG, 1-50 nodes.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	// +required
	Steps []AgentWorkflowStep `json:"steps"`

	// costCeilingUSD, when set, is an informational budget this workflow's costUSD is
	// compared against for display — not currently enforced (no live cutoff mid-run; see
	// AgentWorkflowStatus.CostUSD's own doc for why it's an honest partial, not a
	// guaranteed-accurate total, and therefore not a safe value to hard-enforce against).
	// +optional
	CostCeilingUSD *resource.Quantity `json:"costCeilingUSD,omitempty"`
}

// AgentWorkflowStepStatus mirrors one spec.steps entry's observed state.
type AgentWorkflowStepStatus struct {
	// name matches the corresponding spec.steps[].name.
	// +required
	Name string `json:"name"`

	// phase is this step's own lifecycle state, mirroring the underlying Argo DAG task's
	// node phase (Pending/Running/Succeeded/Failed/Skipped) plus the workflow-level
	// AwaitingApproval when this step's approvalGate suspend node is the one currently
	// running.
	// +kubebuilder:validation:Enum=Pending;AwaitingApproval;Running;Succeeded;Failed;Skipped
	// +optional
	Phase string `json:"phase,omitempty"`

	// outputSummary is this step's own A2A task output, truncated to 1KiB — a bounded
	// preview for `kubectl get -o yaml`, not the authoritative output (a downstream step's
	// own {{steps.<name>.output}} substitution reads the FULL value directly from Argo's
	// own node outputs at compile/patch time, never through this truncated copy).
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	OutputSummary string `json:"outputSummary,omitempty"`

	// sessionRef names the AgentSession this step's A2A call minted, once known.
	// +optional
	SessionRef string `json:"sessionRef,omitempty"`

	// approvalRequestRef names the ApprovalRequest created for this step's approvalGate,
	// once known.
	// +optional
	ApprovalRequestRef string `json:"approvalRequestRef,omitempty"`

	// startedAt/finishedAt mirror the underlying Argo node's own timestamps.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

// AgentWorkflowStatus defines the observed state of AgentWorkflow.
type AgentWorkflowStatus struct {
	// phase is this workflow's coarse-grained lifecycle state, mirroring the underlying
	// Workflow's own pipelinerunner.Phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// workflowRef names the underlying Argo Workflow this spec compiled to and submitted.
	// +optional
	WorkflowRef string `json:"workflowRef,omitempty"`

	// steps mirrors each spec.steps entry's own observed state.
	// +listType=map
	// +listMapKey=name
	// +optional
	Steps []AgentWorkflowStepStatus `json:"steps,omitempty"`

	// costUSD sums every step's own a2acaller-reported usage cost observed SO FAR — an
	// honest partial (matching phase.go's own "an honest partial beats a wrong roll-up"
	// convention): a step whose a2acaller pod never reported usage (e.g. it failed before
	// completing, or the underlying agent's own response carried no usage metadata) is
	// simply absent from this sum rather than assumed zero-cost, so this value can
	// legitimately under-report a workflow's real cost — it is not currently compared
	// against spec.costCeilingUSD for enforcement (see that field's own doc).
	// +optional
	CostUSD *resource.Quantity `json:"costUSD,omitempty"`

	// conditions represent the current state of the AgentWorkflow resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Workflow",type=string,JSONPath=`.status.workflowRef`

// AgentWorkflow is the Schema for the agentworkflows API
type AgentWorkflow struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of AgentWorkflow
	// +required
	Spec AgentWorkflowSpec `json:"spec"`

	// status defines the observed state of AgentWorkflow
	// +optional
	Status AgentWorkflowStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// AgentWorkflowList contains a list of AgentWorkflow
type AgentWorkflowList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []AgentWorkflow `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &AgentWorkflow{}, &AgentWorkflowList{})
		return nil
	})
}
