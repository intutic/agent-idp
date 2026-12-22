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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TenantQuotas bounds a tenant's resource consumption, enforced at admission by the
// ManagedAgent validating webhook (quota check) and monitored by the operator.
type TenantQuotas struct {
	// maxAgents bounds the number of ManagedAgents this tenant may have Ready at once.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxAgents int32 `json:"maxAgents,omitempty"`

	// maxGPUs bounds concurrent accelerator units across this tenant's workloads.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxGPUs int32 `json:"maxGPUs,omitempty"`

	// maxUSDPerDay bounds aggregate daily spend across this tenant's agents.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MaxUSDPerDay *resource.Quantity `json:"maxUSDPerDay,omitempty"`
}

// Tenant.spec.isolationMode values. Only values the platform enforces are in the enum.
const (
	// IsolationModeNamespace isolates a tenant's workloads by Kubernetes namespace (plus the
	// NetworkPolicy, RBAC and sandbox rules the operator lays down per agent).
	IsolationModeNamespace = "namespace"
	// IsolationModeCluster reserves whole member clusters for the tenant: every agent of the
	// tenant runs only on a FleetCluster whose spec.tenant names it, and no other tenant's
	// agent is ever placed there.
	IsolationModeCluster = "cluster"
)

// TenantPlacementSpec is how the tenant's agents may be placed across the fleet.
type TenantPlacementSpec struct {
	// clusterSet names the OCM ManagedClusterSet holding this tenant's reserved clusters. This
	// field is deprecated: a cluster is reserved by its FleetCluster's spec.tenant. When set, the
	// tenant's agents that use the deprecated placement.clusterSet must name it, and other
	// tenants' agents may not.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ClusterSet string `json:"clusterSet,omitempty"`

	// allowThirdPartyClusters lets the tenant's agents run on FleetClusters a third party
	// operates (spec.operator ThirdParty). Such a cluster sees every manifest placed on it:
	// system prompts, tool bindings and model routing. Off by default.
	// +optional
	AllowThirdPartyClusters bool `json:"allowThirdPartyClusters,omitempty"`
}

// TenantSpec defines the desired state of Tenant — cluster-scoped, representing one
// customer/organization on the platform.
// +kubebuilder:validation:XValidation:rule="!has(self.placement) || !has(self.placement.clusterSet) || (has(self.isolationMode) && self.isolationMode == 'cluster')",message="spec.placement.clusterSet is only meaningful with isolationMode=cluster"
type TenantSpec struct {
	// isolationMode selects the multi-tenancy isolation strength for this tenant's
	// workloads.
	//
	// "namespace" (default): a namespace per Workspace, with the operator's NetworkPolicy,
	// RBAC and sandbox rules around every agent. "cluster": whole member clusters reserved for
	// the tenant — the FleetClusters whose spec.tenant names it. The ManagedAgent webhook denies
	// an agent of the tenant without spec.placement, the hub places it only onto those
	// clusters, and runc sandboxes are denied.
	//
	// "vcluster" was in this enum from M0 to 2026-09-22, alongside a then-unenforced
	// "cluster", and is gone for good: a reserved spoke is stronger isolation than a virtual
	// control plane inside a shared cluster, and a second mechanism would deliver less. See
	// docs/roadmap/trigger-gated-evaluation.md.
	// +kubebuilder:validation:Enum=namespace;cluster
	// +kubebuilder:default=namespace
	// +optional
	IsolationMode string `json:"isolationMode,omitempty"`

	// placement is how this tenant's agents may be placed across the fleet.
	// +optional
	Placement *TenantPlacementSpec `json:"placement,omitempty"`

	// residency records this tenant's declared data-residency requirement, informing
	// ProviderPolicy defaults and audit reporting.
	// +optional
	Residency string `json:"residency,omitempty"`

	// billingAccountRef references this tenant's account in the billing system.
	// +optional
	BillingAccountRef string `json:"billingAccountRef,omitempty"`

	// quotas bounds this tenant's resource consumption.
	// +optional
	Quotas TenantQuotas `json:"quotas,omitempty"`
}

// TenantStatus defines the observed state of Tenant.
type TenantStatus struct {
	// reservedClusters lists the Ready FleetClusters reserved for this tenant (spec.tenant).
	// Empty unless isolationMode=cluster; the ClusterIsolationReady condition says why when it
	// is empty in that mode.
	// +optional
	ReservedClusters []string `json:"reservedClusters,omitempty"`

	// conditions represent the current state of the Tenant resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Isolation",type=string,JSONPath=`.spec.isolationMode`
// +kubebuilder:printcolumn:name="Residency",type=string,JSONPath=`.spec.residency`
// +kubebuilder:printcolumn:name="Reserved",type=string,JSONPath=`.status.reservedClusters`

// Tenant is the Schema for the tenants API — cluster-scoped: one Tenant represents one
// customer/organization, spanning every namespace/Workspace bound to it.
type Tenant struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Tenant
	// +required
	Spec TenantSpec `json:"spec"`

	// status defines the observed state of Tenant
	// +optional
	Status TenantStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// TenantList contains a list of Tenant
type TenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Tenant `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Tenant{}, &TenantList{})
		return nil
	})
}
