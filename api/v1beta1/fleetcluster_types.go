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

// Who runs a member cluster (FleetClusterSpec.Operator).
const (
	FleetClusterOperatorPlatform   = "Platform"
	FleetClusterOperatorThirdParty = "ThirdParty"
)

// FleetCluster condition types and reasons.
const (
	// ConditionAvailable is the backend's view of the cluster: joined, accepted and reachable.
	ConditionAvailable = "Available"
	// ConditionConsistent compares what the cluster reports about itself (its ClusterClaims)
	// with this record. False never moves an agent; it is a signal for the fleet admin.
	ConditionConsistent = "Consistent"
	// ConditionCompatible compares the operator version the cluster reports with the hub's
	// minimum. False stops new placements there (agents already there stay); Unknown, a version
	// not yet reported or not a semantic version, does not.
	ConditionCompatible = "Compatible"

	ReasonBackendNotInstalled    = "BackendNotInstalled"
	ReasonBackendNotConfigured   = "BackendNotConfigured"
	ReasonKarmadaClusterNotFound = "KarmadaClusterNotFound"
	ReasonKarmadaClusterNotReady = "KarmadaClusterNotReady"
	ReasonKarmadaClusterReady    = "KarmadaClusterReady"
	// ReasonIdentityChanged: the Karmada Cluster of this name is not the one recorded (its UID
	// differs). The record is frozen: agents already there stay, nothing new is placed, until a
	// fleet admin records the new uid in spec.backend.karmada.uid.
	ReasonIdentityChanged = "IdentityChanged"
	// ReasonPushModeRefused: the Karmada Cluster is in Push mode, which keeps the cluster's
	// credentials on the control plane. Only Pull-mode members are accepted.
	ReasonPushModeRefused        = "PushModeRefused"
	ReasonManagedClusterNotFound = "ManagedClusterNotFound"
	ReasonManagedClusterNotReady = "ManagedClusterNotAvailable"
	ReasonManagedClusterReady    = "ManagedClusterAvailable"
	ReasonDuplicateBackend       = "DuplicateBackend"
	ReasonTenantNotFound         = "TenantNotFound"
	ReasonSpokeAgrees            = "SpokeAgrees"
	ReasonSpokeDisagrees         = "SpokeDisagrees"
	ReasonOperatorCurrent        = "OperatorCurrent"
	ReasonOperatorOutdated       = "OperatorOutdated"
	ReasonOperatorVersionUnknown = "OperatorVersionUnknown"
	ReasonNoMinimumVersion       = "NoMinimumVersion"
)

// FleetClusterOCM names the Open Cluster Management ManagedCluster a FleetCluster is.
type FleetClusterOCM struct {
	// managedCluster is the hub's ManagedCluster name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ManagedCluster string `json:"managedCluster"`
}

// FleetClusterKarmada names the Karmada member Cluster a FleetCluster is, by name and by the
// UID it had when it was recorded: a Cluster deleted and re-registered under the same name (which
// a member's karmada-agent can do) is a different identity.
type FleetClusterKarmada struct {
	// cluster is the Karmada Cluster name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Cluster string `json:"cluster"`
	// uid is the Karmada Cluster's metadata.uid when it was recorded.
	// +kubebuilder:validation:MinLength=1
	// +required
	UID string `json:"uid"`
}

// FleetClusterBackend is the multi-cluster system that delivers agents to the cluster.
// +kubebuilder:validation:XValidation:rule="has(self.ocm) != has(self.karmada)",message="set exactly one of backend.ocm and backend.karmada"
type FleetClusterBackend struct {
	// ocm is an Open Cluster Management ManagedCluster.
	// +optional
	OCM *FleetClusterOCM `json:"ocm,omitempty"`
	// karmada is a Karmada member Cluster, registered in Pull mode.
	// +optional
	Karmada *FleetClusterKarmada `json:"karmada,omitempty"`
}

// Name returns the backend ("ocm" or "karmada") and the cluster's name in it.
func (b FleetClusterBackend) Name() (backend, cluster string) {
	switch {
	case b.OCM != nil:
		return "ocm", b.OCM.ManagedCluster
	case b.Karmada != nil:
		return "karmada", b.Karmada.Cluster
	}
	return "", ""
}

// FleetClusterSpec is the hub's own record of a member cluster. A fleet admin writes it; the
// cluster cannot. Placement reads jurisdiction, region and tenant from here, never from what the
// cluster says about itself.
// +kubebuilder:validation:XValidation:rule="!has(self.labels) || self.labels.all(k, !k.startsWith('fleet.agentidp.io/'))",message="label keys under fleet.agentidp.io/ are reserved: they are derived from jurisdiction, region, operator and backend"
type FleetClusterSpec struct {
	// backend is the multi-cluster system and identity of the cluster. Immutable, except a
	// Karmada uid: pointing a record at another cluster would carry its jurisdiction with it, but
	// recording the new uid of the same cluster, re-registered, is how a fleet admin re-approves it.
	// +kubebuilder:validation:XValidation:rule="has(self.ocm) == has(oldSelf.ocm) && (!has(self.ocm) || self.ocm == oldSelf.ocm) && (!has(self.karmada) || self.karmada.cluster == oldSelf.karmada.cluster)",message="backend is immutable (only backend.karmada.uid may change); delete and recreate the FleetCluster"
	// +required
	Backend FleetClusterBackend `json:"backend"`

	// jurisdiction is where the cluster runs, as the fleet admin asserts it (US, EU, ...).
	// Residency (Tenant.spec.residency and a ModelRoute's ProviderPolicy dataResidency) is checked
	// against it.
	// Unset means no jurisdiction is asserted: only agents with no residency constraint may run
	// there.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9-]{0,62}$`
	// +optional
	Jurisdiction string `json:"jurisdiction,omitempty"`

	// region is the cluster's region, as the fleet admin asserts it (e.g. eu-west).
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9-]{0,62}$`
	// +optional
	Region string `json:"region,omitempty"`

	// tenant reserves the cluster for one Tenant with isolationMode cluster: only that tenant's
	// agents are placed here, and that tenant's agents are placed nowhere else.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Tenant string `json:"tenant,omitempty"`

	// operator is who runs the cluster. A ThirdParty cluster sees every manifest placed on it
	// (system prompts, tool bindings, model routing) and reports its own status; a Tenant must
	// opt in before its agents run there.
	// +kubebuilder:validation:Enum=Platform;ThirdParty
	// +kubebuilder:default=Platform
	// +optional
	Operator string `json:"operator,omitempty"`

	// labels are free-form properties a placement may select on. Keys under fleet.agentidp.io/
	// are reserved.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// cordoned stops new placements onto the cluster. Agents already there stay.
	// +optional
	Cordoned bool `json:"cordoned,omitempty"`

	// sandboxClasses are the SandboxClasses the cluster runs, as the fleet admin asserts them. An
	// agent naming a class (spec.sandbox.className) is placed, and kept, only on clusters listing
	// it. An OCM member also reports the classes Ready there; one listed here and not reported
	// makes the record inconsistent.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=40
	// +listType=set
	// +optional
	SandboxClasses []string `json:"sandboxClasses,omitempty"`
}

// FleetClusterReported is what the cluster says about itself: on OCM its ClusterClaims
// (jurisdiction.agentidp.io, region.agentidp.io, tenant.agentidp.io,
// operator-version.agentidp.io), on Karmada its registered region and the operator version its
// placed agents report. Advisory only: compared with the spec and the hub's minimum version, never
// used to choose where an agent runs.
type FleetClusterReported struct {
	// +optional
	Jurisdiction string `json:"jurisdiction,omitempty"`
	// +optional
	Region string `json:"region,omitempty"`
	// +optional
	Tenant string `json:"tenant,omitempty"`
	// operatorVersion is the version of the Agent-IDP operator the cluster runs.
	// +optional
	OperatorVersion string `json:"operatorVersion,omitempty"`
	// labels are the labels on the backend's record of the cluster (its ManagedCluster or Karmada
	// Cluster), other than the backends' own (*open-cluster-management.io/, *karmada.io/), at most
	// 32. One that spec.labels sets differently makes the record inconsistent.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// zones are the zones a Karmada member registered with. Recorded only: this record asserts no
	// zone to compare them with.
	// +optional
	Zones []string `json:"zones,omitempty"`
	// sandboxClasses are the SandboxClasses Ready on an OCM member, from its
	// sandbox-classes.agentidp.io ClusterClaim. A Karmada member has no channel for them.
	// +optional
	SandboxClasses []string `json:"sandboxClasses,omitempty"`
	// sandboxClassesNotReady are the classes spec.sandboxClasses asserts that the cluster's
	// complete claim does not list Ready. New agents naming one are not placed here; agents
	// already here stay.
	// +optional
	SandboxClassesNotReady []string `json:"sandboxClassesNotReady,omitempty"`
}

// FleetClusterObserved is the backend's own record of the cluster, as last read.
type FleetClusterObserved struct {
	// uid is the backend record's metadata.uid: the ManagedCluster's (OCM) or the Cluster's
	// (Karmada), which spec.backend.karmada.uid must match.
	// +optional
	UID string `json:"uid,omitempty"`
	// syncMode is the Karmada Cluster's spec.syncMode: Pull, or Push (refused).
	// +optional
	SyncMode string `json:"syncMode,omitempty"`
}

// FleetClusterStatus is the observed state of a member cluster.
type FleetClusterStatus struct {
	// observedGeneration is the spec generation the conditions describe.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// observed is the backend's record of the cluster: its identity and, on Karmada, sync mode.
	// +optional
	Observed *FleetClusterObserved `json:"observed,omitempty"`

	// reported is what the cluster reports about itself.
	// +optional
	Reported *FleetClusterReported `json:"reported,omitempty"`

	// clusterSet is the OCM ManagedClusterSet the cluster belongs to: the hub-assigned
	// cluster.open-cluster-management.io/clusterset label, which OCM's admission lets only the hub
	// set. A placement selects it as fleet.agentidp.io/cluster-set.
	// +optional
	ClusterSet string `json:"clusterSet,omitempty"`

	// conditions: Available (the backend reaches the cluster), Consistent (the cluster's own
	// claims agree with this record), Compatible (its operator is not older than the hub's
	// minimum) and Ready (eligible for placement: available, the only record of its backend
	// identity, and its reserved tenant exists).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Jurisdiction",type=string,JSONPath=`.spec.jurisdiction`
// +kubebuilder:printcolumn:name="Region",type=string,JSONPath=`.spec.region`
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenant`
// +kubebuilder:printcolumn:name="Operator",type=string,JSONPath=`.spec.operator`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Consistent",type=string,JSONPath=`.status.conditions[?(@.type=="Consistent")].status`

// FleetCluster is the hub's record of one member cluster of the fleet: which backend delivers to
// it, and the properties placement trusts (jurisdiction, region, tenant reservation, operator).
// Cluster-scoped and written by fleet admins only, so a member cluster cannot change where it is
// said to be.
type FleetCluster struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec is the fleet admin's record of the cluster.
	// +required
	Spec FleetClusterSpec `json:"spec"`

	// status is the observed state of the cluster.
	// +optional
	Status FleetClusterStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// FleetClusterList contains a list of FleetCluster
type FleetClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []FleetCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &FleetCluster{}, &FleetClusterList{})
		return nil
	})
}
