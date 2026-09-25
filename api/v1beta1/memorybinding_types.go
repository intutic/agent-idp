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

// Named constants mirroring MemoryBindingSpec.Scope's own CRD enum. session is the one scope
// that does NOT require dlpPolicyRef (see MemoryBindingSpec's own CEL rule) — a session-scoped
// binding is torn down with its own AgentSession, never the kind of durable, cross-session
// store DLP review exists to gate.
const (
	MemoryScopeSession  = "session"
	MemoryScopeEpisodic = "episodic"
	MemoryScopeSemantic = "semantic"
	MemoryScopeShared   = "shared"
)

// MemoryQuota bounds one binding's own storage footprint. Both fields are independent caps
// (either alone is enough to trigger QuotaHealthy=False) — see
// MemoryBindingReconciler.reconcileUsage's own doc for how a quota breach is enforced
// (Degraded-style: QuotaHealthy=False never blocks the aggregate Ready, matching
// phase.go's own "a quota breach shouldn't make a working binding read as broken" posture,
// only as something needing attention).
type MemoryQuota struct {
	// maxVectors caps the row count this binding's own collection may hold.
	// +optional
	MaxVectors *int64 `json:"maxVectors,omitempty"`

	// maxBytes caps this binding's own collection's on-disk size.
	// +optional
	MaxBytes *resource.Quantity `json:"maxBytes,omitempty"`
}

// MemoryBindingSpec defines the desired state of MemoryBinding — one agent's own claim
// against a MemoryClass, provisioning a least-privilege schema/role (pgvector) or collection
// (milvus/kaito-rag) scoped to just this binding.
//
// +kubebuilder:validation:XValidation:rule="self.scope == 'session' || has(self.dlpPolicyRef)",message="dlpPolicyRef is required for persistent scopes (episodic, semantic, shared)"
type MemoryBindingSpec struct {
	// agentRef names the ManagedAgent (in this namespace) this binding serves.
	// +required
	AgentRef string `json:"agentRef"`

	// memoryClassRef names the (cluster-scoped) MemoryClass this binding provisions
	// against.
	// +required
	MemoryClassRef string `json:"memoryClassRef"`

	// scope classifies how long this binding's own data persists and, per this type's own
	// CEL rule, whether dlpPolicyRef is required: session data is torn down with its own
	// AgentSession; episodic/semantic/shared are persistent and therefore DLP-gated.
	// +kubebuilder:validation:Enum=session;episodic;semantic;shared
	// +required
	Scope string `json:"scope"`

	// retentionSeconds bounds how long this binding's own rows live before the
	// reconciler's periodic sweep reclaims them. Zero/unset means no automatic expiry.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RetentionSeconds *int64 `json:"retentionSeconds,omitempty"`

	// quota bounds this binding's own storage footprint.
	// +optional
	Quota *MemoryQuota `json:"quota,omitempty"`

	// dlpPolicyRef names the GuardrailPolicy (in this namespace) whose dlp rules the
	// memory-mcp write path enforces before persisting anything. Required for every scope
	// except session — see this type's own CEL rule.
	// +optional
	DLPPolicyRef string `json:"dlpPolicyRef,omitempty"`
}

// MemoryBindingUsage mirrors this binding's own observed storage footprint, polled from the
// provider (pgvector: pg_total_relation_size + a row count) on a 60s requeue — an eventually-
// consistent gauge, not a live-enforced write-time limit (see
// MemoryBindingReconciler.reconcileUsage's own doc).
type MemoryBindingUsage struct {
	// vectors is the observed row count in this binding's own collection.
	// +optional
	Vectors int64 `json:"vectors,omitempty"`

	// bytes is the observed on-disk size of this binding's own collection.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`

	// lastMeasured is when usage was last polled.
	// +optional
	LastMeasured *metav1.Time `json:"lastMeasured,omitempty"`
}

// MemoryBindingEmbedding records how a binding's memories are embedded, fixed at provisioning
// so a later change to the class cannot silently mix embedding spaces in one collection.
type MemoryBindingEmbedding struct {
	// endpoint is the OpenAI-compatible base URL memory-mcp calls /embeddings on.
	Endpoint string `json:"endpoint,omitempty"`
	// model is the embedding model requested there.
	Model string `json:"model,omitempty"`
	// dimension is the vector width the collection was created with.
	Dimension int32 `json:"dimension,omitempty"`
}

// MemoryBindingStatus defines the observed state of MemoryBinding.
type MemoryBindingStatus struct {
	// provider is the MemoryClass provider this binding was provisioned against, set once;
	// memory-mcp selects its backend from it.
	// +optional
	Provider string `json:"provider,omitempty"`

	// embedding is how this binding's memories are embedded; nil means memory_search is a
	// text match.
	// +optional
	Embedding *MemoryBindingEmbedding `json:"embedding,omitempty"`

	// collection names the provisioned schema/collection this binding writes to
	// (provider-specific: a Postgres schema name for pgvector, a collection for milvus).
	// +optional
	Collection string `json:"collection,omitempty"`

	// credentialSecret names the Secret (in this namespace) holding this binding's own
	// least-privilege provider credential.
	// +optional
	CredentialSecret string `json:"credentialSecret,omitempty"`

	// usage mirrors this binding's own observed storage footprint against quota.
	// +optional
	Usage MemoryBindingUsage `json:"usage,omitzero"`

	// conditions represent the current state of the MemoryBinding resource: Provisioned
	// (the schema/role/collection exists), CredentialReady (its credential Secret is
	// projected), QuotaHealthy (Degraded-style — False never blocks the aggregate Ready),
	// and the aggregate Ready itself.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.memoryClassRef`
// +kubebuilder:printcolumn:name="Scope",type=string,JSONPath=`.spec.scope`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`

// MemoryBinding is the Schema for the memorybindings API
type MemoryBinding struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MemoryBinding
	// +required
	Spec MemoryBindingSpec `json:"spec"`

	// status defines the observed state of MemoryBinding
	// +optional
	Status MemoryBindingStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MemoryBindingList contains a list of MemoryBinding
type MemoryBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MemoryBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &MemoryBinding{}, &MemoryBindingList{})
		return nil
	})
}
