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

// PipelineBindingSpec defines the desired state of PipelineBinding — links a
// ManagedAgent/ModelPool to Argo WorkflowTemplates and their trigger source.
type PipelineBindingSpec struct {
	// workflowTemplates names the WorkflowTemplates this binding wires up.
	// +required
	WorkflowTemplates PipelineBindingWorkflowTemplates `json:"workflowTemplates"`

	// trigger selects how pipeline runs are initiated. "reconciler" (the operator
	// creates Workflow objects directly) is the only implementation in the MVP;
	// "argo-events" is reserved for a later external-trigger integration.
	// +kubebuilder:validation:Enum=reconciler;argo-events
	// +kubebuilder:default=reconciler
	// +optional
	Trigger string `json:"trigger,omitempty"`

	// artifactRepoRef optionally overrides the platform-default artifact repository
	// (S3/GCS bucket reference) used by triggered pipeline runs.
	// +optional
	ArtifactRepoRef string `json:"artifactRepoRef,omitempty"`
}

// PipelineBindingStatus defines the observed state of PipelineBinding.
type PipelineBindingStatus struct {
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
