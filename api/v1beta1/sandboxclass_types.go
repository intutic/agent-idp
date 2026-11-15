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

// Sandbox providers a SandboxClass names (SandboxClassSpec.Provider).
const (
	// SandboxProviderAgentSandbox runs the harness in an agent-sandbox Sandbox under a RuntimeClass.
	SandboxProviderAgentSandbox = "agent-sandbox"
	// SandboxProviderSubstrate runs the harness as an Agent Substrate actor in a WorkerPool of one
	// Substrate sandbox class (gvisor or microvm), reached through kagent 1.0.
	SandboxProviderSubstrate = "substrate"
)

// Isolation levels a SandboxClass asserts (SandboxClassSpec.Isolation).
const (
	// SandboxIsolationSandboxed: the workload does not share the host kernel (gVisor, a microVM,
	// Kata). A Tenant whose isolationMode is not "namespace" needs it.
	SandboxIsolationSandboxed = "Sandboxed"
	// SandboxIsolationHostKernel: the workload shares the node's kernel (runc).
	SandboxIsolationHostKernel = "HostKernel"
)

// Agent Substrate sandbox classes (SandboxClassSubstrate.SandboxClass), Substrate's own
// WorkerPool.spec.sandboxClasses[].name values.
const (
	SubstrateSandboxClassGVisor  = "gvisor"
	SubstrateSandboxClassMicroVM = "microvm"
)

// SandboxClassSubstrate is a Substrate class's pool: what each agent namespace's WorkerPool for
// this class runs.
// +kubebuilder:validation:XValidation:rule="has(self.snapshotLocation) == has(oldSelf.snapshotLocation) && (!has(self.snapshotLocation) || self.snapshotLocation == oldSelf.snapshotLocation)",message="snapshotLocation is immutable: an actor that owns a snapshot keeps its location"
type SandboxClassSubstrate struct {
	// sandboxClass is Substrate's sandbox runtime family. microvm needs nodes offering /dev/kvm
	// (Substrate requests the ate.dev/kvm device for its workers). Immutable, as a WorkerPool's is.
	// +kubebuilder:validation:Enum=gvisor;microvm
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="sandboxClass is immutable: a WorkerPool cannot change its sandbox class"
	// +required
	SandboxClass string `json:"sandboxClass"`

	// sandboxConfig names a cluster-scoped Substrate SandboxConfig of the same class. Empty uses
	// the class's default (the SandboxConfig annotated sandboxconfig.ate.dev/is-class-default).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SandboxConfig string `json:"sandboxConfig,omitempty"`

	// workerImage is the Substrate worker image, which must match the class (ateworker-gvisor or
	// ateworker-microvm). Empty takes the image of kagent's own pool, which is valid only when
	// that pool runs the same class.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	WorkerImage string `json:"workerImage,omitempty"`

	// workerReplicas is each namespace pool's worker count. 0 takes the operator's default
	// (the chart's kagent.workerReplicas).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	// +optional
	WorkerReplicas int32 `json:"workerReplicas,omitempty"`

	// snapshotLocation is where the class's actors keep their snapshots, an object-store URI
	// under the install's one storage back-end (its scheme must match the operator's default
	// location, KAGENT_SNAPSHOT_LOCATION). Empty uses that default. Immutable. Needs Substrate's
	// PerTemplateSnapshotLocation preview gate.
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9+.-]*://[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*/?$`
	// +optional
	SnapshotLocation string `json:"snapshotLocation,omitempty"`
}

// SandboxClassAgentSandbox is an agent-sandbox class's pod shape.
type SandboxClassAgentSandbox struct {
	// runtimeClassName is the RuntimeClass the sandbox pod runs under, used as written (the
	// operator's SANDBOX_RUNTIME_CLASS_NAMES mapping applies only to sandbox.runtime).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	RuntimeClassName string `json:"runtimeClassName"`
}

// SandboxClassSpec names a sandbox provider and its parameters.
// +kubebuilder:validation:XValidation:rule="self.provider == oldSelf.provider",message="provider is immutable"
// +kubebuilder:validation:XValidation:rule="(self.provider == 'substrate') == has(self.substrate) && (self.provider == 'agent-sandbox') == has(self.agentSandbox)",message="set exactly the block matching provider: substrate or agentSandbox"
type SandboxClassSpec struct {
	// provider runs this class's sandboxes: agent-sandbox (a Sandbox pod under a RuntimeClass)
	// or substrate (an Agent Substrate actor, through kagent 1.0). Immutable.
	// +kubebuilder:validation:Enum=agent-sandbox;substrate
	// +required
	Provider string `json:"provider"`

	// isolation is what the class's sandboxes share with the node, as the platform admin asserts
	// it: Sandboxed (their own kernel or an application kernel) or HostKernel. A Tenant whose
	// isolationMode is not namespace may use only Sandboxed classes.
	// +kubebuilder:validation:Enum=Sandboxed;HostKernel
	// +kubebuilder:default=Sandboxed
	// +optional
	Isolation string `json:"isolation,omitempty"`

	// substrate configures a substrate class.
	// +optional
	Substrate *SandboxClassSubstrate `json:"substrate,omitempty"`

	// agentSandbox configures an agent-sandbox class.
	// +optional
	AgentSandbox *SandboxClassAgentSandbox `json:"agentSandbox,omitempty"`
}

// SandboxClassStatus says whether the class's backend exists on this cluster.
type SandboxClassStatus struct {
	// conditions: Ready is True when the provider's backend is installed here (agent-sandbox: the
	// RuntimeClass and the SandboxClaim API; substrate: the WorkerPool API, the SandboxConfig and,
	// for microvm, a node offering ate.dev/kvm).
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
// +kubebuilder:printcolumn:name="Isolation",type=string,JSONPath=`.spec.isolation`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 40",message="a SandboxClass name is at most 40 characters: a Substrate class's pools are named <kagent pool>-<class>, a 63-character label value"

// SandboxClass names a sandbox provider an agent (spec.sandbox.className) runs its harness in,
// the way a StorageClass names a volume provisioner. A platform admin writes it; it is Ready
// only on a cluster where its backend is installed.
type SandboxClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec names the provider and its parameters.
	// +required
	Spec SandboxClassSpec `json:"spec"`

	// status says whether the provider's backend exists on this cluster.
	// +optional
	Status SandboxClassStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// SandboxClassList contains a list of SandboxClass
type SandboxClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []SandboxClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &SandboxClass{}, &SandboxClassList{})
		return nil
	})
}
