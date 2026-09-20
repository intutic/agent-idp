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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Named constants mirroring MemoryClassSpec.Provider's own CRD enum — the CRD-level enum
// marker remains the source of truth; these exist for Go code (pkg/memory's registry keys,
// tests) to reference instead of repeating the string literal.
const (
	MemoryProviderPgvector = "pgvector"
	MemoryProviderMilvus   = "milvus"
	MemoryProviderKaitoRAG = "kaito-rag"
)

// Named constants mirroring MemoryClassSpec.ReclaimPolicy's own CRD enum, matching Kubernetes'
// own PersistentVolumeReclaimPolicy vocabulary (Retain/Delete) rather than inventing a new one.
const (
	MemoryReclaimPolicyRetain = "Retain"
	MemoryReclaimPolicyDelete = "Delete"
)

// MemoryClassAdminSecretRef locates the Secret holding the admin credential a MemoryClass's
// provisioner authenticates with — namespaced separately from any one MemoryBinding since a
// MemoryClass is cluster-scoped and its admin credential is an operator/platform concern, not
// a tenant one.
type MemoryClassAdminSecretRef struct {
	// name is the Secret's own name.
	// +required
	Name string `json:"name"`
	// namespace is the Secret's own namespace.
	// +required
	Namespace string `json:"namespace"`
}

// MemoryClassProvisioner locates the administrative connection a MemoryBinding's
// provisioning flow uses to create its own least-privilege schema/role/collection.
type MemoryClassProvisioner struct {
	// endpoint is the provider's administrative connection endpoint (e.g. a Postgres
	// "host:port" for pgvector).
	// +required
	Endpoint string `json:"endpoint"`

	// adminSecretRef names the Secret this class's provisioner authenticates with.
	// +required
	AdminSecretRef MemoryClassAdminSecretRef `json:"adminSecretRef"`
}

// MemoryClassSpec defines the desired state of MemoryClass — the D16 memory reference-backend
// registration, one MemoryClass per available memory backend deployment (a pgvector-enabled
// Postgres endpoint, a Milvus cluster, a KAITO RAGEngine), analogous to a StorageClass:
// declarative and referenced by name from MemoryBinding, with no reconciler or status of its
// own — a MemoryClass exists once its admin correctly provisions the endpoint it names, the
// same "just a reference" posture Kubernetes' own StorageClass/IngressClass/RuntimeClass take.
type MemoryClassSpec struct {
	// provider selects which memory backend this class provisions collections against.
	// pgvector is this milestone's reference implementation (pkg/memory/pgvector); milvus
	// and kaito-rag are registered as ProviderDeferred stubs (see pkg/memory's own doc).
	// +kubebuilder:validation:Enum=pgvector;milvus;kaito-rag
	// +required
	Provider string `json:"provider"`

	// provisioner locates the administrative endpoint this class's bindings provision
	// against.
	// +required
	Provisioner MemoryClassProvisioner `json:"provisioner"`

	// residency records this class's own data-residency location — checked against a
	// binding's Workspace/Tenant residency at admission (this milestone) and re-checked by
	// the controller; enforced at PLACEMENT by M23, not here.
	// +optional
	Residency string `json:"residency,omitempty"`

	// reclaimPolicy governs what happens to a binding's own schema/collection data when the
	// MemoryBinding using this class is deleted: Retain leaves the data (the default — data
	// loss must be opt-in), Delete drops the schema/role (or collection) in the finalizer.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	// +optional
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`

	// parameters carries provider-specific provisioning knobs (e.g. pgvector's own
	// embedding dimension) too provider-specific to model as typed fields.
	// +optional
	Parameters map[string]string `json:"parameters,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="ReclaimPolicy",type=string,JSONPath=`.spec.reclaimPolicy`

// MemoryClass is the Schema for the memoryclasses API
type MemoryClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MemoryClass
	// +required
	Spec MemoryClassSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// MemoryClassList contains a list of MemoryClass
type MemoryClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MemoryClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &MemoryClass{}, &MemoryClassList{})
		return nil
	})
}
