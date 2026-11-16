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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Machine is what a KubeVirt sandbox boots: the template's spec.template.spec, copied into each
// sandbox by the platform.
type Machine struct {
	// containerDisk is the guest's boot disk, a KubeVirt container disk
	// (quay.io/containerdisks/ubuntu:24.04). The guest needs cloud-init and systemd; the platform's
	// conformance suite also needs sh and python3.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +required
	ContainerDisk string `json:"containerDisk"`

	// cpu is the guest's cores.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +kubebuilder:default=1
	// +optional
	CPU int32 `json:"cpu,omitempty"`

	// memory is the guest's memory.
	// +kubebuilder:default="1Gi"
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// SandboxRequest is spec.sandbox, the platform's part (Sandbox Provider Contract v1alpha1).
type SandboxRequest struct {
	// tokenSecretName is the Secret (key "token") the exec daemon accepts as its bearer.
	// +required
	TokenSecretName string `json:"tokenSecretName"`
	// execImage is the platform's exec daemon image. This provider runs the daemon from its own
	// exec disk, built from that image, and does not pull it.
	// +optional
	ExecImage string `json:"execImage,omitempty"`
	// image is a caller's image. A KubeVirt sandbox boots its template's disk: one is refused.
	// +optional
	Image string `json:"image,omitempty"`
	// env is set for every command.
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// user is NonRoot (commands run as the guest's uid 1000) or Root.
	// +kubebuilder:validation:Enum=NonRoot;Root
	// +optional
	User string `json:"user,omitempty"`
	// resources' limits, when set, size the guest in place of the template's cpu and memory.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// podLabels go on the virt-launcher pod, which the service's NetworkPolicies select.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`
}

// KubeVirtSandboxSpec is the template's machine and the platform's request.
type KubeVirtSandboxSpec struct {
	Machine `json:",inline"`

	// sandbox is the platform's part.
	// +required
	Sandbox SandboxRequest `json:"sandbox"`
}

// KubeVirtSandboxStatus is the contract's status.
type KubeVirtSandboxStatus struct {
	// ready is true once the exec daemon accepts connections.
	// +optional
	Ready bool `json:"ready,omitempty"`
	// address is the daemon's host:port.
	// +optional
	Address string `json:"address,omitempty"`
	// failureMessage says why the sandbox cannot run.
	// +optional
	FailureMessage string `json:"failureMessage,omitempty"`
	// phase is the VirtualMachineInstance's.
	// +optional
	Phase string `json:"phase,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=kvsbx
// +kubebuilder:metadata:labels="sandbox.agentidp.io/v1alpha1=v1alpha1"
// +kubebuilder:metadata:annotations="sandbox.agentidp.io/controller=kubevirt-sandbox-provider-system/kubevirt-sandbox-provider-controller-manager"
// +kubebuilder:printcolumn:name="Ready",type=boolean,JSONPath=`.status.ready`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// KubeVirtSandbox is one sandbox: a KubeVirt VirtualMachineInstance running the platform's exec
// daemon. The platform's sandbox server creates it; this provider runs it.
type KubeVirtSandbox struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec KubeVirtSandboxSpec `json:"spec"`

	// +optional
	Status KubeVirtSandboxStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// KubeVirtSandboxList contains a list of KubeVirtSandbox
type KubeVirtSandboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []KubeVirtSandbox `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &KubeVirtSandbox{}, &KubeVirtSandboxList{})
		return nil
	})
}
