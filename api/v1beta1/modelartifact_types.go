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

// ModelArtifactProvenance records integrity/license metadata verified by the onboarding
// pipeline.
type ModelArtifactProvenance struct {
	// sha256 is the expected checksum of the artifact. When unset, the onboarding
	// pipeline computes and records the observed checksum on first verification
	// (trust-on-first-use) rather than blocking — see status.observedSha256.
	// +optional
	SHA256 string `json:"sha256,omitempty"`

	// licenseGate expresses the allow/deny policy evaluated against the artifact's
	// detected license.
	// +optional
	LicenseGate LicenseGate `json:"licenseGate,omitempty"`
}

// ModelArtifactSpec defines the desired state of ModelArtifact — a model's source,
// format, and provenance/license gate, verified by the model-onboarding Argo pipeline.
// +kubebuilder:validation:XValidation:rule="(self.format == 'image') == (self.source.type == 'oci')",message="format image is exactly an oci source: an image that serves the model"
type ModelArtifactSpec struct {
	// source is the model's origin (Hugging Face Hub, OCI, S3, GCS, or PVC).
	// +required
	Source SourceRef `json:"source"`

	// format is the artifact's serialization format; image for a model that ships as an image that
	// serves it (an NVIDIA NIM, source type oci), which a nim ServingClass's pools run.
	// +kubebuilder:validation:Enum=safetensors;gguf;lora;image
	// +required
	Format string `json:"format"`

	// quantization selects a quantization/precision profile applied during onboarding.
	// +kubebuilder:validation:Enum=none;gguf;awq;gptq;fp8;int8;int4;unsloth-dynamic
	// +kubebuilder:default=none
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// provenance records integrity/license verification configuration.
	// +optional
	Provenance ModelArtifactProvenance `json:"provenance,omitempty"`
}

// ModelArtifactStatus defines the observed state of ModelArtifact.
type ModelArtifactStatus struct {
	// phase is the coarse-grained onboarding phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// observedSha256 records the checksum computed by the onboarding pipeline. Matched
	// against spec.provenance.sha256 when set; recorded as trust-on-first-use otherwise.
	// +optional
	ObservedSHA256 string `json:"observedSha256,omitempty"`

	// uri is the resolved, in-cluster-reachable storage location of the onboarded
	// artifact (e.g. an S3 URI under the platform's model store), populated once Verified.
	// +optional
	URI string `json:"uri,omitempty"`

	// conditions represent the current state of the ModelArtifact resource, including
	// Verified and LicenseApproved.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Format",type=string,JSONPath=`.spec.format`
// +kubebuilder:printcolumn:name="Verified",type=string,JSONPath=`.status.conditions[?(@.type=="Verified")].status`
// +kubebuilder:printcolumn:name="LicenseApproved",type=string,JSONPath=`.status.conditions[?(@.type=="LicenseApproved")].status`

// ModelArtifact is the Schema for the modelartifacts API
type ModelArtifact struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ModelArtifact
	// +required
	Spec ModelArtifactSpec `json:"spec"`

	// status defines the observed state of ModelArtifact
	// +optional
	Status ModelArtifactStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelArtifactList contains a list of ModelArtifact
type ModelArtifactList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelArtifact `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ModelArtifact{}, &ModelArtifactList{})
		return nil
	})
}
