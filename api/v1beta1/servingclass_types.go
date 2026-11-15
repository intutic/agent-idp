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

// Serving providers a ServingClass names (ServingClassSpec.Provider).
const (
	// ServingProviderAIBrix serves a Standalone vLLM pool with AIBrix's controllers: LoRA adapters
	// as ModelAdapters and autoscaling as a PodAutoscaler.
	ServingProviderAIBrix = "aibrix"
)

// Autoscalers an AIBrix class may give its pools (ServingClassAIBrix.Autoscaler).
const (
	// AIBrixAutoscalerNone keeps the pool's own autoscaling (HPA or KEDA).
	AIBrixAutoscalerNone = "None"
	AIBrixAutoscalerHPA  = "HPA"
	AIBrixAutoscalerKPA  = "KPA"
	AIBrixAutoscalerAPA  = "APA"
)

// ServingClassAIBrix configures an aibrix class.
type ServingClassAIBrix struct {
	// adapters turns a pool's spec.adapters into AIBrix ModelAdapters: vLLM loads them at run time
	// and each is routed to only the replicas that loaded it.
	// +optional
	Adapters bool `json:"adapters,omitempty"`

	// autoscaler scales the pool with an AIBrix PodAutoscaler of this strategy in place of the
	// pool's HPA; None keeps the pool's own (HPA or KEDA). A pool scaled by queue depth (KEDA)
	// cannot take one: two autoscalers on one Deployment fight.
	// +kubebuilder:validation:Enum=None;HPA;KPA;APA
	// +kubebuilder:default=None
	// +optional
	Autoscaler string `json:"autoscaler,omitempty"`
}

// ServingClassSpec names a serving provider and its parameters.
// +kubebuilder:validation:XValidation:rule="self.provider == oldSelf.provider",message="provider is immutable"
// +kubebuilder:validation:XValidation:rule="(self.provider == 'aibrix') == has(self.aibrix)",message="set exactly the block matching provider: aibrix"
type ServingClassSpec struct {
	// provider serves the class's pools: aibrix (AIBrix's controllers beside the pool's vLLM
	// Deployment). Immutable.
	// +kubebuilder:validation:Enum=aibrix
	// +required
	Provider string `json:"provider"`

	// aibrix configures an aibrix class.
	// +optional
	AIBrix *ServingClassAIBrix `json:"aibrix,omitempty"`
}

// ServingClassStatus says whether the class's provider is installed here.
type ServingClassStatus struct {
	// conditions: Ready is True when the APIs the class turns on are served here (aibrix: the
	// ModelAdapter API for adapters, the PodAutoscaler API for an autoscaler).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the generation Ready was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ServingClass names how a ModelPool (spec.serving.className) is served beyond its engine, the
// way a StorageClass names a provisioner. A platform admin writes it; it is Ready only on a
// cluster where its provider is installed.
type ServingClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec names the provider and its parameters.
	// +required
	Spec ServingClassSpec `json:"spec"`

	// status says whether the provider is installed here.
	// +optional
	Status ServingClassStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ServingClassList contains a list of ServingClass.
type ServingClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ServingClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ServingClass{}, &ServingClassList{})
		return nil
	})
}
