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

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// PlatformInventorySpec is empty: the inventory is observed, not configured. The one object is
// named "cluster" (the chart creates it).
type PlatformInventorySpec struct{}

// InventoryComponent is one upstream the platform integrates with, as this cluster runs it.
type InventoryComponent struct {
	// name is the upstream's (e.g. kagent, kueue).
	// +required
	Name string `json:"name"`

	// api is the API the platform uses from it (group/version, Kind), and apiServed whether this
	// cluster serves it. Empty for an upstream that serves no Kubernetes API.
	API       string `json:"api"`
	APIServed bool   `json:"apiServed"`

	// controller is where its controller is looked for (<namespace>/<Deployment>), ready whether
	// that Deployment is Available, and version its first container's image tag.
	Controller string `json:"controller"`
	Ready      bool   `json:"ready"`
	// +optional
	Version string `json:"version,omitempty"`
}

// AcceleratorMechanism is what hands an accelerator to a pod.
// +kubebuilder:validation:Enum=DevicePlugin;DRA;KAI
type AcceleratorMechanism string

const (
	AcceleratorDevicePlugin AcceleratorMechanism = "DevicePlugin"
	AcceleratorDRA          AcceleratorMechanism = "DRA"
	// AcceleratorKAI is KAI Scheduler sharing a GPU, which it holds for as long as a share of it is used.
	AcceleratorKAI AcceleratorMechanism = "KAI"
)

// InventoryAccelerator is one class of accelerator, as one mechanism hands it out.
type InventoryAccelerator struct {
	// class is the platform's name for it (such as gpu-l4), or its node's label for one the platform
	// has no name for.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Class string `json:"class"`

	// +required
	Mechanism AcceleratorMechanism `json:"mechanism"`

	// sharing is how several pods share one accelerator. allocatable and requested then count shares,
	// except for kai, which counts the GPUs it shares.
	// +kubebuilder:validation:Enum=none;timeslice;mps;mig;kai
	// +required
	Sharing string `json:"sharing"`

	// nodes is how many nodes have it, allocatable how many of it they offer, and requested how many
	// of those pods have asked for.
	// +required
	Nodes int32 `json:"nodes"`
	// +required
	Allocatable int64 `json:"allocatable"`
	// +required
	Requested int64 `json:"requested"`
}

// PlatformInventoryStatus is what the cluster runs.
type PlatformInventoryStatus struct {
	// components are the upstreams, by name.
	// +listType=map
	// +listMapKey=name
	// +optional
	Components []InventoryComponent `json:"components,omitempty"`

	// providers are the out-of-tree sandbox providers, one per external SandboxClass, by class
	// name: its sandbox kind, whether that is served, and its controller.
	// +listType=map
	// +listMapKey=name
	// +optional
	Providers []InventoryComponent `json:"providers,omitempty"`

	// accelerators are the cluster's GPUs, listed while efficiency reports are on.
	// +listType=map
	// +listMapKey=class
	// +listMapKey=mechanism
	// +listMapKey=sharing
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Accelerators []InventoryAccelerator `json:"accelerators,omitempty"`

	// observedTime is when the inventory last changed.
	// +optional
	ObservedTime *metav1.Time `json:"observedTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="the one PlatformInventory is named cluster"
// +kubebuilder:printcolumn:name="Observed",type=date,JSONPath=`.status.observedTime`

// PlatformInventory lists the upstreams this platform integrates with (kagent, Agent Substrate,
// agent-sandbox, Argo, Kueue, KubeRay, ...) and, for each, whether this cluster serves its API,
// whether its controller is Available, and at which version. It is read-only: the platform
// installs none of them (bootstrap does).
type PlatformInventory struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +optional
	Spec PlatformInventorySpec `json:"spec,omitzero"`

	// +optional
	Status PlatformInventoryStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PlatformInventoryList contains a list of PlatformInventory.
type PlatformInventoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PlatformInventory `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PlatformInventory{}, &PlatformInventoryList{})
		return nil
	})
}
