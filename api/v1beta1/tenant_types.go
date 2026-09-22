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
	// +optional
	MaxUSDPerDay *resource.Quantity `json:"maxUSDPerDay,omitempty"`
}

// TenantSpec defines the desired state of Tenant — cluster-scoped, representing one
// customer/organization on the platform.
type TenantSpec struct {
	// isolationMode selects the multi-tenancy isolation strength for this tenant's
	// workloads. Only "namespace" is implemented, so only "namespace" is accepted.
	//
	// "vcluster" and "cluster" were in this enum from M0 to 2026-09-22 and enforced NOTHING
	// beyond a runc-sandbox denial: a tenant declaring `cluster` — a claim a regulated
	// customer makes deliberately and audits — got the same namespace as one declaring
	// nothing. A declaration the platform accepts and does not enforce is a defect (it is
	// the reason kaito-rag stays a stub), so the values are gone until they mean something.
	// "cluster" returns when it is backed by OCM placement onto a tenant-reserved spoke;
	// "vcluster" is not coming back, a spoke being the stronger isolation. See
	// docs/roadmap/trigger-gated-evaluation.md.
	// +kubebuilder:validation:Enum=namespace
	// +kubebuilder:default=namespace
	// +optional
	IsolationMode string `json:"isolationMode,omitempty"`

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
