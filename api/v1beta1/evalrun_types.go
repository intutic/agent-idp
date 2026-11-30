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

// EvalRun phases.
const (
	EvalRunPending   = "Pending"
	EvalRunRunning   = "Running"
	EvalRunSucceeded = "Succeeded"
	EvalRunFailed    = "Failed"
)

// EvalRunSpec names the PipelineBinding whose evaluation (spec.eval) this run executes.
type EvalRunSpec struct {
	// pipelineBindingRef names the PipelineBinding, in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pipelineBindingRef is immutable"
	// +required
	PipelineBindingRef string `json:"pipelineBindingRef"`
}

// EvalRunSummary is the runner's summary of a finished run.
type EvalRunSummary struct {
	// trials is how many trials ran; rewarded how many reported a reward; errors how many raised.
	Trials   int32 `json:"trials"`
	Rewarded int32 `json:"rewarded"`
	Errors   int32 `json:"errors"`

	// meanReward is the mean of the trials' rewards, and rewardSEM its standard error, as decimals.
	// +optional
	MeanReward string `json:"meanReward,omitempty"`
	// +optional
	RewardSEM string `json:"rewardSEM,omitempty"`

	// results lists where the trials and summary were uploaded.
	// +optional
	Results []string `json:"results,omitempty"`

	// message is why results are missing (an upload error) or the first trial exception.
	// +optional
	Message string `json:"message,omitempty"`
}

// EvalRunStatus is the run's progress and outcome.
type EvalRunStatus struct {
	// phase is Pending, Running, Succeeded (the runner finished) or Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
	// +optional
	Phase string `json:"phase,omitempty"`

	// job is the runner Job.
	// +optional
	Job string `json:"job,omitempty"`

	// agentGeneration is the evaluated ManagedAgent's generation when the run started.
	// +optional
	AgentGeneration int64 `json:"agentGeneration,omitempty"`

	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// summary is the runner's summary, once it finished.
	// +optional
	Summary *EvalRunSummary `json:"summary,omitempty"`

	// conditions: Started (the Job exists, or why not).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Binding",type=string,JSONPath=`.spec.pipelineBindingRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Mean reward",type=string,JSONPath=`.status.summary.meanReward`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// EvalRun is one run of a PipelineBinding's evaluation: a Harbor runner Job in this namespace,
// and its summary once it finishes.
type EvalRun struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of EvalRun
	// +required
	Spec EvalRunSpec `json:"spec"`

	// status defines the observed state of EvalRun
	// +optional
	Status EvalRunStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EvalRunList contains a list of EvalRun
type EvalRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EvalRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &EvalRun{}, &EvalRunList{})
		return nil
	})
}
