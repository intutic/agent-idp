/*
Copyright 2026.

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

// SandboxTemplateBody is spec.template: what each sandbox of a class is made from.
type SandboxTemplateBody struct {
	// spec is copied into each KubeVirtSandbox.
	// +required
	Spec Machine `json:"spec"`
}

// KubeVirtSandboxTemplateSpec holds the template.
type KubeVirtSandboxTemplateSpec struct {
	// +required
	Template SandboxTemplateBody `json:"template"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:labels="sandbox.agentidp.io/v1alpha1=v1alpha1"
// +kubebuilder:printcolumn:name="Disk",type=string,JSONPath=`.spec.template.spec.containerDisk`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// KubeVirtSandboxTemplate is a platform admin's machine for a SandboxClass of provider external
// (templateRef: {apiGroup: kubevirt.sandbox.agentidp.io, kind: KubeVirtSandboxTemplate, name}).
type KubeVirtSandboxTemplate struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec KubeVirtSandboxTemplateSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// KubeVirtSandboxTemplateList contains a list of KubeVirtSandboxTemplate
type KubeVirtSandboxTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []KubeVirtSandboxTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &KubeVirtSandboxTemplate{}, &KubeVirtSandboxTemplateList{})
		return nil
	})
}
