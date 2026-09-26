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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PipelineBindingWorkflowTemplates names the Argo (Cluster)WorkflowTemplates this binding
// wires up for its bound ManagedAgent/ModelPool.
type PipelineBindingWorkflowTemplates struct {
	// onboarding names the model-onboarding WorkflowTemplate.
	// +optional
	Onboarding string `json:"onboarding,omitempty"`
	// finetune names the fine-tune/export WorkflowTemplate.
	// +optional
	Finetune string `json:"finetune,omitempty"`
	// eval names an evaluation-harness WorkflowTemplate.
	// +optional
	Eval string `json:"eval,omitempty"`
}

// PipelineBindingEvents is the Argo Events wiring for trigger=argo-events (row 6, M19b): one
// event source, calendar or webhook, and the AgentWorkflow every event starts a copy of. The
// operator renders an EventSource and a Sensor in the pipelines namespace (where the EventBus
// is); the Sensor's Kubernetes trigger creates an AgentWorkflow in this binding's namespace per
// event, with the target's spec snapshotted at render time and the event's payload as the
// first step's input, so governance (approval gates, cost ceilings, guardrails) applies to
// event-driven runs exactly as to hand-made ones.
//
// +kubebuilder:validation:XValidation:rule="has(self.calendar) != has(self.webhook)",message="exactly one of events.calendar or events.webhook must be set"
type PipelineBindingEvents struct {
	// calendar fires on a cron schedule.
	// +optional
	Calendar *PipelineBindingCalendarEvent `json:"calendar,omitempty"`

	// webhook fires on an HTTP POST to the EventSource's service.
	// +optional
	Webhook *PipelineBindingWebhookEvent `json:"webhook,omitempty"`

	// target names what every event runs.
	// +required
	Target PipelineBindingEventTarget `json:"target"`
}

// PipelineBindingCalendarEvent is a cron trigger.
type PipelineBindingCalendarEvent struct {
	// schedule is a standard five-field cron expression, e.g. "*/5 * * * *".
	// +kubebuilder:validation:MinLength=9
	// +required
	Schedule string `json:"schedule"`
}

// PipelineBindingWebhookEvent is an HTTP trigger. The EventSource listens on port 12000 at
// endpoint; the request body (JSON) becomes the run's first-step input, taken from bodyKey.
type PipelineBindingWebhookEvent struct {
	// endpoint is the URL path the webhook accepts POSTs on.
	// +kubebuilder:validation:Pattern=`^/`
	// +kubebuilder:default="/run"
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// bodyKey is the JSON key of the POST body whose value becomes the first step's input.
	// +kubebuilder:default="text"
	// +optional
	BodyKey string `json:"bodyKey,omitempty"`
}

// PipelineBindingEventTarget names the AgentWorkflow (in this binding's namespace) each
// event runs a copy of.
type PipelineBindingEventTarget struct {
	// workflowRef is the AgentWorkflow whose spec is snapshotted into every run.
	// +required
	WorkflowRef string `json:"workflowRef"`
}

// PipelineBindingSpec defines the desired state of PipelineBinding — links a
// ManagedAgent/ModelPool to Argo WorkflowTemplates and their trigger source.
//
// +kubebuilder:validation:XValidation:rule="(has(self.trigger) && self.trigger == 'argo-events') == has(self.events)",message="events is required with trigger argo-events, and only then"
type PipelineBindingSpec struct {
	// workflowTemplates names the WorkflowTemplates this binding wires up.
	// +required
	WorkflowTemplates PipelineBindingWorkflowTemplates `json:"workflowTemplates"`

	// trigger selects how pipeline runs are initiated: "reconciler" (the operator submits
	// the named WorkflowTemplates itself) or "argo-events" (an EventSource + Sensor start an
	// AgentWorkflow per event — see events).
	// +kubebuilder:validation:Enum=reconciler;argo-events
	// +kubebuilder:default=reconciler
	// +optional
	Trigger string `json:"trigger,omitempty"`

	// events is the Argo Events wiring for trigger argo-events.
	// +optional
	Events *PipelineBindingEvents `json:"events,omitempty"`

	// artifactRepoRef optionally overrides the platform-default artifact repository
	// (S3/GCS bucket reference) used by triggered pipeline runs.
	// +optional
	ArtifactRepoRef string `json:"artifactRepoRef,omitempty"`
}

// PipelineBindingStatus defines the observed state of PipelineBinding.
type PipelineBindingStatus struct {
	// boundAgents lists the ManagedAgents in this namespace whose spec.pipelineBindingRef
	// names this binding.
	// +optional
	BoundAgents []string `json:"boundAgents,omitempty"`

	// eventSource and sensor name the Argo Events objects rendered in the pipelines
	// namespace for trigger argo-events.
	// +optional
	EventSource string `json:"eventSource,omitempty"`
	// +optional
	Sensor string `json:"sensor,omitempty"`

	// webhookURL is where a webhook event source accepts POSTs, in-cluster.
	// +optional
	WebhookURL string `json:"webhookURL,omitempty"`

	// onboardingRun is the Argo Workflow the reconciler trigger submitted once from
	// workflowTemplates.onboarding, when that template is named.
	// +optional
	OnboardingRun string `json:"onboardingRun,omitempty"`

	// conditions represent the current state of the PipelineBinding resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.spec.trigger`

// PipelineBinding is the Schema for the pipelinebindings API
type PipelineBinding struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of PipelineBinding
	// +required
	Spec PipelineBindingSpec `json:"spec"`

	// status defines the observed state of PipelineBinding
	// +optional
	Status PipelineBindingStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PipelineBindingList contains a list of PipelineBinding
type PipelineBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PipelineBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PipelineBinding{}, &PipelineBindingList{})
		return nil
	})
}
