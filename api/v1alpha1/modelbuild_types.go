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

// ModelBuildBase references the base model this build fine-tunes from.
type ModelBuildBase struct {
	// artifactRef references a provenance-verified ModelArtifact to use as the base model.
	// +required
	ArtifactRef string `json:"artifactRef"`
}

// ModelBuildDataset references the fine-tuning dataset.
type ModelBuildDataset struct {
	// type identifies the dataset source system.
	// +kubebuilder:validation:Enum=s3;gcs;huggingface;pvc
	// +required
	Type string `json:"type"`
	// ref is the source-specific reference.
	// +required
	Ref string `json:"ref"`
}

// ModelBuildExport declares one export produced by this build.
type ModelBuildExport struct {
	// format is the export's serialization format.
	// +kubebuilder:validation:Enum=safetensors;lora;gguf
	// +required
	Format string `json:"format"`

	// target names the consuming backend for this export (e.g. "vllm", "vllm-dynamic-lora",
	// "ollama") — informational metadata consumed by the publish step.
	// +required
	Target string `json:"target"`

	// quant optionally selects a quantization level for gguf exports.
	// +optional
	Quant string `json:"quant,omitempty"`
}

// ModelBuildSpec defines the desired state of ModelBuild — an Unsloth fine-tune or
// conversion job, executed as an Argo Workflow.
type ModelBuildSpec struct {
	// method selects the build/fine-tune method.
	// +kubebuilder:validation:Enum=unsloth-qlora;unsloth-lora;convert;quantize
	// +required
	Method string `json:"method"`

	// base references the base model.
	// +required
	Base ModelBuildBase `json:"base"`

	// dataset references the fine-tuning dataset. Required for unsloth-qlora/unsloth-lora;
	// omitted for convert/quantize methods.
	// +optional
	Dataset *ModelBuildDataset `json:"dataset,omitempty"`

	// exports lists the artifacts this build should produce and publish.
	// +kubebuilder:validation:MinItems=1
	// +required
	Exports []ModelBuildExport `json:"exports"`

	// pipelineRef names the Argo WorkflowTemplate implementing this build.
	// +required
	PipelineRef string `json:"pipelineRef"`
}

// ModelBuildStatus defines the observed state of ModelBuild.
type ModelBuildStatus struct {
	// workflowRef names the Argo Workflow submitted for this build.
	// +optional
	WorkflowRef string `json:"workflowRef,omitempty"`

	// phase is the coarse-grained build phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// conditions represent the current state of the ModelBuild resource, including
	// TrainingComplete.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// exportedArtifactRefs names the ModelArtifacts published for spec.exports, in the
	// same order, once TrainingComplete. Populated once and never re-derived afterward —
	// see the ModelBuild reconciler's doc for why.
	// +optional
	ExportedArtifactRefs []string `json:"exportedArtifactRefs,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Method",type=string,JSONPath=`.spec.method`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Workflow",type=string,JSONPath=`.status.workflowRef`

// ModelBuild is the Schema for the modelbuilds API
type ModelBuild struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ModelBuild
	// +required
	Spec ModelBuildSpec `json:"spec"`

	// status defines the observed state of ModelBuild
	// +optional
	Status ModelBuildStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelBuildList contains a list of ModelBuild
type ModelBuildList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelBuild `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ModelBuild{}, &ModelBuildList{})
		return nil
	})
}
