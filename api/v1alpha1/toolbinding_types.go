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

// ToolBindingToolRef identifies the tool resource this binding brokers credentials for.
type ToolBindingToolRef struct {
	// kind identifies the tool resource type.
	// +kubebuilder:validation:Enum=RemoteMCPServer;MCPServer;Service
	// +required
	Kind string `json:"kind"`
	// name is the tool resource's name.
	// +required
	Name string `json:"name"`
}

// ToolBindingSpec defines the desired state of ToolBinding — links an agent to a tool and
// its brokered credential source. SPIFFE/SPIRE-based credential brokering is deferred
// past the MVP (see the implementation plan's deferred list); the secret path below is
// the initial implementation.
type ToolBindingSpec struct {
	// agentRef names the ManagedAgent this binding applies to.
	// +required
	AgentRef string `json:"agentRef"`

	// toolRef identifies the bound tool.
	// +required
	ToolRef ToolBindingToolRef `json:"toolRef"`

	// credentialSource selects how the tool credential is obtained. "spiffe" is reserved
	// for the deferred SPIFFE/SPIRE workload-identity brokering path.
	// +kubebuilder:validation:Enum=secret;spiffe
	// +kubebuilder:default=secret
	// +optional
	CredentialSource string `json:"credentialSource,omitempty"`

	// secretRef names the Secret holding the tool credential, for credentialSource=secret.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
}

// ToolBindingStatus defines the observed state of ToolBinding.
type ToolBindingStatus struct {
	// conditions represent the current state of the ToolBinding resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef`
// +kubebuilder:printcolumn:name="Tool",type=string,JSONPath=`.spec.toolRef.name`

// ToolBinding is the Schema for the toolbindings API
type ToolBinding struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ToolBinding
	// +required
	Spec ToolBindingSpec `json:"spec"`

	// status defines the observed state of ToolBinding
	// +optional
	Status ToolBindingStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ToolBindingList contains a list of ToolBinding
type ToolBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ToolBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ToolBinding{}, &ToolBindingList{})
		return nil
	})
}
