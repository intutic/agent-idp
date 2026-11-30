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
	corev1 "k8s.io/api/core/v1"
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
	// eval names an evaluation-harness WorkflowTemplate. It is only checked to exist; the
	// binding's own evaluation, which the platform runs, is spec.eval.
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

// PipelineBindingEventTarget names what each event runs: a copy of an AgentWorkflow (in this
// binding's namespace), or the binding's evaluation (spec.eval) as an EvalRun.
//
// +kubebuilder:validation:XValidation:rule="has(self.workflowRef) != (has(self.eval) && self.eval)",message="exactly one of target.workflowRef or target.eval: true must be set"
type PipelineBindingEventTarget struct {
	// workflowRef is the AgentWorkflow whose spec is snapshotted into every run.
	// +optional
	WorkflowRef string `json:"workflowRef,omitempty"`

	// eval starts an EvalRun of the binding's spec.eval per event.
	// +optional
	Eval bool `json:"eval,omitempty"`
}

// PipelineBindingEval is the binding's evaluation: a Harbor run (images/harbor-runner) as a Job
// in the binding's namespace, its trials in a Native SandboxService's sandboxes. Each run is an
// EvalRun, made by hand, per event (events.target.eval), or when the evaluated agent changes
// (agent.runOnChange). It is a Job in the tenant's namespace rather than an Argo pipeline: the
// pipelines of every tenant share one namespace and one ServiceAccount.
type PipelineBindingEval struct {
	// sandboxServiceRef names the Native SandboxService in this namespace whose sandboxes the
	// trials run in. Its auth.serviceAccounts must list serviceAccountName.
	// +kubebuilder:validation:MinLength=1
	// +required
	SandboxServiceRef string `json:"sandboxServiceRef"`

	// serviceAccountName is the runner's ServiceAccount in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +required
	ServiceAccountName string `json:"serviceAccountName"`

	// args are `harbor run`'s arguments: the dataset or task path, the agent, the concurrency.
	// Each run's Harbor job is named after its EvalRun unless args name one (--job-name).
	// +kubebuilder:validation:MinItems=1
	// +required
	Args []string `json:"args"`

	// agent evaluates a ManagedAgent in this namespace in place of a Harbor agent named in args.
	// +optional
	Agent *PipelineBindingEvalAgent `json:"agent,omitempty"`

	// results uploads each run's trials and summary under url/<namespace>/<run>/.
	// +optional
	Results *PipelineBindingEvalResults `json:"results,omitempty"`

	// env is added to the runner's environment: a model key for Harbor's own agents, a replay
	// budget (AGENTIDP_REPLAY_BUDGET_USD).
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// image overrides the operator's runner image.
	// +optional
	Image string `json:"image,omitempty"`

	// historyLimit is how many finished EvalRuns of this binding are kept; older ones are deleted.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	// +optional
	HistoryLimit int32 `json:"historyLimit,omitempty"`
}

// PipelineBindingEvalAgent names the ManagedAgent an evaluation runs.
type PipelineBindingEvalAgent struct {
	// name is the ManagedAgent, in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// method is how the agent is evaluated: Replay runs the coding CLI its harness wraps with its
	// model and instructions; Bridge sends each trial to the agent itself (docs/guides/harbor.md).
	// +kubebuilder:validation:Enum=Replay;Bridge
	// +kubebuilder:default=Replay
	// +optional
	Method string `json:"method,omitempty"`

	// runOnChange starts an EvalRun whenever the agent's spec changes (its generation), once the
	// agent is Ready, the first time included.
	// +optional
	RunOnChange bool `json:"runOnChange,omitempty"`
}

// PipelineBindingEvalResults is where a run's results go: any S3 API.
type PipelineBindingEvalResults struct {
	// url is s3://<bucket>/<prefix>.
	// +kubebuilder:validation:Pattern=`^s3://[^/]+`
	// +required
	URL string `json:"url"`

	// endpoint is the S3 API's URL, for a store other than AWS S3.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// credentialsSecretRef names a Secret in this namespace with keys accessKeyId and
	// secretAccessKey.
	// +kubebuilder:validation:MinLength=1
	// +required
	CredentialsSecretRef string `json:"credentialsSecretRef"`
}

// PipelineBindingSpec defines the desired state of PipelineBinding — links a
// ManagedAgent/ModelPool to Argo WorkflowTemplates and their trigger source.
//
// +kubebuilder:validation:XValidation:rule="(has(self.trigger) && self.trigger == 'argo-events') == has(self.events)",message="events is required with trigger argo-events, and only then"
// +kubebuilder:validation:XValidation:rule="!has(self.events) || !has(self.events.target.eval) || !self.events.target.eval || has(self.eval)",message="events.target.eval needs spec.eval"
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

	// eval is the binding's evaluation, run as EvalRuns.
	// +optional
	Eval *PipelineBindingEval `json:"eval,omitempty"`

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

	// evalAgentGeneration is the evaluated agent's generation the last runOnChange EvalRun was
	// started for.
	// +optional
	EvalAgentGeneration int64 `json:"evalAgentGeneration,omitempty"`

	// lastEvalRun is the EvalRun this controller started last.
	// +optional
	LastEvalRun string `json:"lastEvalRun,omitempty"`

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
