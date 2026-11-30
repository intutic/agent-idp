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
// +kubebuilder:validation:Enum=TrueForge;Native
type SandboxServiceFlavor string

const (
	// SandboxServiceFlavorTrueForge serves TrueForge's "truefoundry" sandbox provider contract (POST
	// /exec, POST /files/upload): see docs/guides/trueforge.md.
	SandboxServiceFlavorTrueForge SandboxServiceFlavor = "TrueForge"
	// SandboxServiceFlavorNative serves the platform's own sandbox API (/v1/sandboxes): a caller
	// creates a sandbox from an image it names, runs commands, moves files both ways and deletes
	// it. See docs/guides/sandbox-services.md.
	SandboxServiceFlavorNative SandboxServiceFlavor = "Native"
)

// Native sandbox users (SandboxServiceNative.User).
const (
	SandboxUserNonRoot = "NonRoot"
	SandboxUserRoot    = "Root"
)

// Native sandbox egress (SandboxServiceNative.Egress).
const (
	SandboxEgressNone     = "None"
	SandboxEgressInternet = "Internet"
)

// SandboxServiceSpec defines the desired state of SandboxService.
// +kubebuilder:validation:XValidation:rule="self.flavor == 'TrueForge' ? (has(self.trueForge) && !has(self.native)) : (has(self.native) && !has(self.trueForge))",message="set exactly the block matching flavor: trueForge or native"
// +kubebuilder:validation:XValidation:rule="self.flavor != 'Native' || (has(self.auth) && ((has(self.auth.apiKeySecretRef) && size(self.auth.apiKeySecretRef) > 0) || (has(self.auth.serviceAccounts) && size(self.auth.serviceAccounts) > 0)))",message="the Native flavor needs auth: name the callers' service accounts or an API key Secret"
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || !self.expose || (has(self.auth) && ((has(self.auth.apiKeySecretRef) && size(self.auth.apiKeySecretRef) > 0) || (has(self.auth.serviceAccounts) && size(self.auth.serviceAccounts) > 0)))",message="expose needs auth: a service reachable from outside the cluster must require a credential"
// +kubebuilder:validation:XValidation:rule="has(self.className) ? (has(oldSelf.className) && self.className == oldSelf.className) : !has(oldSelf.className)",message="className is fixed for the service's lifetime: recreate the service"
type SandboxServiceSpec struct {
	// className names the SandboxClass the sandboxes run in. On an agent-sandbox class each sandbox
	// is a pod under the class's RuntimeClass (in place of runtime). On a substrate class each is an
	// Agent Substrate actor, suspended while idle with its memory, processes and files kept, and
	// deleted after idleTTLSeconds; the image must then be pinned by digest, runtime left at its
	// default, and codeMode and egressCIDRs unset, and the namespace needs a Workspace (the class's
	// WorkerPool is the Workspace's). Unset keeps each sandbox an agent-sandbox SandboxClaim under
	// runtime. Fixed for the service's lifetime.
	// +kubebuilder:validation:MaxLength=40
	// +optional
	ClassName string `json:"className,omitempty"`

	// flavor is the sandbox protocol served.
	// +required
	Flavor SandboxServiceFlavor `json:"flavor"`

	// trueForge configures the TrueForge flavor.
	// +optional
	TrueForge SandboxServiceTrueForge `json:"trueForge,omitzero"`

	// native configures the Native flavor.
	// +optional
	Native *SandboxServiceNative `json:"native,omitempty"`

	// callers are the namespaces whose pods may reach the service in the cluster (its
	// NetworkPolicy). Without auth, this is what keeps everyone else out: TrueForge 0.180.0's
	// sandbox client sends no credential.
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
	// one, so an idle sandbox is deleted after this. On a sandbox class it is suspended, its memory
	// kept, after a quarter of this (at most five minutes).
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

	// auth makes callers present a credential as their bearer: one of the API keys, or a projected
	// service-account token (audience "agentidp-sandbox") of one of the listed accounts.
	// +optional
	Auth *SandboxServiceAuth `json:"auth,omitempty"`

	// expose also serves the service on the shared Gateway at /sandbox/<namespace>/<name>/, for
	// callers outside the cluster (status.externalURL). It needs auth.
	// +optional
	Expose bool `json:"expose,omitempty"`

	// codeMode serves TrueForge's Code Mode: a NATS the service runs, which TrueForge connects to
	// over a WebSocket (status.codeModeURL, its sandbox provider's nats_bridge_url) and each
	// sandbox's code reaches on localhost:4444. Only the callers' namespaces reach the TrueForge
	// side, which carries no credential, so Code Mode is for a TrueForge in the cluster; the
	// sandboxes' side may only make requests and read their replies.
	// +optional
	CodeMode bool `json:"codeMode,omitempty"`
}

// SandboxServiceAuth is how a SandboxService's callers authenticate.
type SandboxServiceAuth struct {
	// apiKeySecretRef names a Secret in this namespace whose every key holds an accepted API key
	// (a static bearer: what a TrueForge configured with an auth token sends).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	APIKeySecretRef string `json:"apiKeySecretRef,omitempty"`

	// serviceAccounts are the service accounts whose projected tokens (audience
	// "agentidp-sandbox") are accepted.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	ServiceAccounts []SandboxServiceAccount `json:"serviceAccounts,omitempty"`
}

// SandboxServiceAccount names a service account.
type SandboxServiceAccount struct {
	// +kubebuilder:validation:MinLength=1
	// +required
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`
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

// SandboxServiceNative configures the Native flavor.
type SandboxServiceNative struct {
	// images are the image prefixes a caller may start a sandbox from, matched against the image's
	// full name (docker.io/library/ added to a short one). Empty allows only spec.image.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	// +listType=atomic
	// +optional
	Images []string `json:"images,omitempty"`

	// user is who a sandbox's commands run as: NonRoot (the default, the platform's sandbox user)
	// or Root (user 0 with the runtime's default capabilities, never privileged, for task images
	// that install packages). Root runs only on a Sandboxed runtime, and not where the cluster
	// assigns user IDs (OpenShift).
	// +kubebuilder:validation:Enum=NonRoot;Root
	// +kubebuilder:default=NonRoot
	// +optional
	User string `json:"user,omitempty"`

	// egress is what a sandbox may reach: None (DNS and egressCIDRs only, as without native) or
	// Internet (everything but private and link-local addresses).
	// +kubebuilder:validation:Enum=None;Internet
	// +kubebuilder:default=None
	// +optional
	Egress string `json:"egress,omitempty"`

	// gateway admits a sandbox to the platform's gateway, where an agent run inside it (a Harbor
	// installed agent, say) calls the model router with a virtual key. The gateway authenticates
	// every route; egressCIDRs cannot open it on CNIs that apply CIDR rules to external addresses
	// only (Cilium).
	// +optional
	Gateway bool `json:"gateway,omitempty"`

	// docker lets a caller start a Docker sandbox ("docker": true when it creates one): its
	// container runs privileged inside its VM, for a Docker daemon of its own (Harbor's compose
	// tasks and image builds). Needs user Root and sandboxes under a Kata RuntimeClass (handler
	// kata*), whose runtime gives a privileged container the guest's devices and none of the
	// node's (privileged_without_host_devices, as kata-deploy configures it).
	// +optional
	Docker bool `json:"docker,omitempty"`
}

// SandboxServiceStatus defines the observed state of SandboxService.
type SandboxServiceStatus struct {
	// observedGeneration is the spec generation last rendered.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// url is the service's in-cluster address: TrueForge's TRUEFOUNDRY_SANDBOX_SERVER_URL.
	// +optional
	URL string `json:"url,omitempty"`

	// externalURL is its address on the shared Gateway, when exposed.
	// +optional
	ExternalURL string `json:"externalURL,omitempty"`

	// codeModeURL is the NATS WebSocket TrueForge's Code Mode connects to, with codeMode.
	// +optional
	CodeModeURL string `json:"codeModeURL,omitempty"`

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
