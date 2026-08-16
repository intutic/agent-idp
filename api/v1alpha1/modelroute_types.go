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

// ModelRouteSpec defines the desired state of ModelRoute — preference order and
// constraints for a ManagedAgent's model requests. Referenced by
// ManagedAgent.spec.model.modelRouteRef; evaluated against a ProviderPolicy both at
// admission (fail-closed webhook) and at runtime (provider router), using the same pure
// policy-evaluation code so the two checks can never diverge (see pkg/providerrouter).
type ModelRouteSpec struct {
	// preference lists provider/model identifiers in fallback order.
	// +kubebuilder:validation:MinItems=1
	// +required
	Preference []string `json:"preference"`

	// providerPolicyRef names the ProviderPolicy constraining this route's preference
	// list (allowed providers, denied jurisdictions, budgets).
	// +required
	ProviderPolicyRef string `json:"providerPolicyRef"`

	// maxUSDPerDay caps spend routed through this ModelRoute.
	// +optional
	MaxUSDPerDay *resource.Quantity `json:"maxUSDPerDay,omitempty"`

	// fallbackOn lists the conditions that trigger advancing to the next preference entry.
	// +kubebuilder:validation:items:Enum=rate-limit;outage;budget
	// +optional
	FallbackOn []string `json:"fallbackOn,omitempty"`
}

// ModelRouteStatus defines the observed state of ModelRoute.
type ModelRouteStatus struct {
	// conditions represent the current state of the ModelRoute resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="ProviderPolicy",type=string,JSONPath=`.spec.providerPolicyRef`

// ModelRoute is the Schema for the modelroutes API
type ModelRoute struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ModelRoute
	// +required
	Spec ModelRouteSpec `json:"spec"`

	// status defines the observed state of ModelRoute
	// +optional
	Status ModelRouteStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelRouteList contains a list of ModelRoute
type ModelRouteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelRoute `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ModelRoute{}, &ModelRouteList{})
		return nil
	})
}
