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

// SandboxServiceFlavor names the sandbox protocol a SandboxService serves.
// +kubebuilder:validation:Enum=TrueForge
type SandboxServiceFlavor string

const (
	// SandboxServiceFlavorTrueForge serves TrueForge's "truefoundry" sandbox provider contract (POST
	// /exec, POST /files/upload): see docs/guides/trueforge.md.
	SandboxServiceFlavorTrueForge SandboxServiceFlavor = "TrueForge"
)

// SandboxServiceSpec defines the desired state of SandboxService.
type SandboxServiceSpec struct {
	// flavor is the sandbox protocol served.
	// +required
	Flavor SandboxServiceFlavor `json:"flavor"`

	// trueForge configures the TrueForge flavor.
	// +required
	TrueForge SandboxServiceTrueForge `json:"trueForge"`

	// callers are the namespaces whose pods may reach the service. TrueForge's sandbox client
	// sends no credential, so this is what keeps everyone else out.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +required
	Callers []string `json:"callers"`

	// image is the sandboxes' image: it needs a POSIX shell and GNU coreutils (TrueForge runs
	// stat, base64 and timeout in it), and Python for TrueForge's skill downloader.
	// +kubebuilder:default="python:3.12-slim-bookworm"
	// +optional
	Image string `json:"image,omitempty"`

	// runtime is the sandboxes' RuntimeClass.
	// +kubebuilder:validation:Enum=gvisor;kata;runc
	// +kubebuilder:default=gvisor
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// resources are each sandbox's.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitzero"`

	// maxSandboxes bounds how many sandboxes run at once; a command for a new sandbox past it is
	// refused.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +kubebuilder:default=20
	// +optional
	MaxSandboxes int32 `json:"maxSandboxes,omitempty"`

	// idleTTLSeconds is how long a sandbox lives after its last command: TrueForge never deletes
	// one, so an idle sandbox is deleted after this.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:default=1800
	// +optional
	IdleTTLSeconds int32 `json:"idleTTLSeconds,omitempty"`

	// egressCIDRs are the networks the sandboxes may reach (with DNS when any are listed); none
	// means no egress at all.
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	EgressCIDRs []string `json:"egressCIDRs,omitempty"`

	// tenantRef names the platform Tenant the sandboxes' seconds are billed to.
	// +optional
	TenantRef string `json:"tenantRef,omitempty"`
}

// SandboxServiceTrueForge configures the TrueForge flavor.
type SandboxServiceTrueForge struct {
	// tenantName is the TrueForge tenant served: TrueForge names a sandbox "<tenant>.<uuid>",
	// and a command for any other tenant's sandbox is refused.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[^.\s]+$`
	// +required
	TenantName string `json:"tenantName"`
}

// SandboxServiceStatus defines the observed state of SandboxService.
type SandboxServiceStatus struct {
	// observedGeneration is the spec generation last rendered.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// url is the service's in-cluster address: TrueForge's TRUEFOUNDRY_SANDBOX_SERVER_URL.
	// +optional
	URL string `json:"url,omitempty"`

	// activeSandboxes is how many sandboxes exist.
	// +optional
	ActiveSandboxes int32 `json:"activeSandboxes,omitempty"`

	// conditions: Ready (the server runs).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Flavor",type=string,JSONPath=`.spec.flavor`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.status.url`
// +kubebuilder:printcolumn:name="Active",type=integer,JSONPath=`.status.activeSandboxes`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`

// SandboxService serves an agent product's sandbox protocol from the platform's sandboxes: each
// sandbox the product asks for is a gVisor sandbox in this namespace, with the egress, resources
// and lifetime set here.
type SandboxService struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of SandboxService
	// +required
	Spec SandboxServiceSpec `json:"spec"`

	// status defines the observed state of SandboxService
	// +optional
	Status SandboxServiceStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// SandboxServiceList contains a list of SandboxService
type SandboxServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []SandboxService `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &SandboxService{}, &SandboxServiceList{})
		return nil
	})
}
