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

// Package memory defines the Provisioner interface each MemoryClassSpec.Provider value
// implements, plus the registry used to look one up by name — the same Register/Get/Names
// shape pkg/backends and pkg/guardrails both already use: pgvector (pkg/memory/pgvector), milvus
// (pkg/memory/milvus) and kaito-rag (pkg/memory/kaitorag). The embedding configuration every
// provider shares lives here (Embedding, EmbeddingFromClass, WithEmbedding).
package memory

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Usage mirrors one MemoryBinding's own observed storage footprint, polled against its
// quota on a periodic requeue — an eventually-consistent gauge, never a live write-time
// enforcement point (a Provisioner has no hook into the memory-mcp write path itself).
type Usage struct {
	// Vectors is the observed row count in this binding's own collection.
	Vectors int64
	// Bytes is the observed on-disk size of this binding's own collection.
	Bytes int64
}

// ProvisionResult carries what a successful Provision call produced.
type ProvisionResult struct {
	// Collection names the schema/collection Provision created — mirrored onto
	// MemoryBinding.status.collection verbatim.
	Collection string
	// Credential is the least-privilege credential data to project into mb's own Secret
	// (MemoryBindingReconciler.credentialSecretName), keyed however this provider's own
	// consumers expect (pgvector: "dsn"; milvus: uri/username/password/collection/database)
	// plus the shared keys WithEmbedding adds.
	Credential map[string][]byte
	// Embedding is how the collection's rows are embedded — nil when the class names no
	// embedding endpoint and memory_search falls back to a text match.
	Embedding *Embedding
}

// Embedding is a MemoryClass's embedding configuration (MemoryClassSpec.Parameters), as
// recorded on the binding's status and projected into its credential Secret for memory-mcp.
type Embedding struct {
	Endpoint  string
	Model     string
	Dimension int32
	// APIKey is the bearer for Endpoint; projected into the credential Secret, never status.
	APIKey string
}

// Credential Secret keys shared by every provider: memory-mcp reads the provider and the
// embedding configuration from the binding's own credential Secret, so it needs neither the
// MemoryClass nor the admin namespace's Secrets.
const (
	CredentialKeyProvider           = "provider"
	CredentialKeyEmbeddingEndpoint  = "embeddingEndpoint"
	CredentialKeyEmbeddingModel     = "embeddingModel"
	CredentialKeyEmbeddingDimension = "embeddingDimension"
	CredentialKeyEmbeddingAPIKey    = "embeddingApiKey"
)

// DefaultDimension is the vector width when a MemoryClass leaves "dimension" unset — the
// width of the common 1536-d OpenAI-style embeddings.
const DefaultDimension = 1536

// Dimension reads MemoryClassSpec.Parameters["dimension"], defaulting to DefaultDimension.
func Dimension(class *platformv1beta1.MemoryClass) int32 {
	if raw := class.Spec.Parameters[platformv1beta1.MemoryParamDimension]; raw != "" {
		if d, err := strconv.Atoi(raw); err == nil && d > 0 {
			return int32(d)
		}
	}
	return DefaultDimension
}

// EmbeddingFromClass reads the class's embedding parameters; nil when no endpoint or model is
// set. The API key Secret (embeddingApiKeySecret, in the admin Secret's namespace, key
// "api-key") is optional: an endpoint that needs no key works without one.
func EmbeddingFromClass(ctx context.Context, c client.Client, class *platformv1beta1.MemoryClass) (*Embedding, error) {
	endpoint := class.Spec.Parameters[platformv1beta1.MemoryParamEmbeddingEndpoint]
	model := class.Spec.Parameters[platformv1beta1.MemoryParamEmbeddingModel]
	if endpoint == "" || model == "" {
		return nil, nil
	}
	e := &Embedding{Endpoint: endpoint, Model: model, Dimension: Dimension(class)}
	if name := class.Spec.Parameters[platformv1beta1.MemoryParamEmbeddingAPIKeySecret]; name != "" {
		secret := &corev1.Secret{}
		key := client.ObjectKey{Namespace: class.Spec.Provisioner.AdminSecretRef.Namespace, Name: name}
		if err := c.Get(ctx, key, secret); err != nil {
			return nil, fmt.Errorf("reading embedding API key Secret %s: %w", key, err)
		}
		e.APIKey = string(secret.Data["api-key"])
		if e.APIKey == "" {
			return nil, fmt.Errorf("embedding API key Secret %s has no %q key", key, "api-key")
		}
	}
	return e, nil
}

// WithEmbedding adds the provider name and the embedding configuration to a provisioner's
// credential map, so memory-mcp finds everything it needs in one Secret. An Embedding without
// an endpoint (kaito-rag: the engine embeds) records the model for status only — memory-mcp
// builds an embedder of its own only when both endpoint and model are present.
func WithEmbedding(credential map[string][]byte, provider string, e *Embedding) map[string][]byte {
	credential[CredentialKeyProvider] = []byte(provider)
	if e == nil {
		return credential
	}
	if e.Endpoint != "" {
		credential[CredentialKeyEmbeddingEndpoint] = []byte(e.Endpoint)
	}
	credential[CredentialKeyEmbeddingModel] = []byte(e.Model)
	credential[CredentialKeyEmbeddingDimension] = []byte(strconv.Itoa(int(e.Dimension)))
	if e.APIKey != "" {
		credential[CredentialKeyEmbeddingAPIKey] = []byte(e.APIKey)
	}
	return credential
}

// Provisioner implements one MemoryClassSpec.Provider value's own provisioning lifecycle
// against class on behalf of mb.
type Provisioner interface {
	// Provision creates mb's own least-privilege schema/role (or collection) against
	// class. MUST be idempotent against being called again before the caller has
	// durably recorded success (a retry after a partial failure) — see each
	// implementation's own doc for exactly what "idempotent" means for it — but the
	// caller is expected to stop calling Provision at all once mb.status already
	// reflects success (status.collection and status.credentialSecret both set): a
	// generated credential is not necessarily recoverable from the provider itself
	// (pgvector: the role's password isn't independently queryable), so this is a
	// provision-once contract, not a reconcile-every-pass one.
	Provision(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (ProvisionResult, error)

	// Usage polls mb's own observed storage footprint. Safe to call on every reconcile
	// pass once provisioned.
	Usage(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (Usage, error)

	// Deprovision reclaims mb's own schema/role (or collection) — called only when
	// class.Spec.ReclaimPolicy == MemoryReclaimPolicyDelete (Retain, the default, leaves
	// the data and never calls this). Idempotent: called repeatedly during MemoryBinding
	// deletion until it returns nil, matching backends.Backend.Teardown's own contract.
	Deprovision(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) error
}

// Factory constructs a Provisioner implementation.
type Factory func() Provisioner

var registry = map[string]Factory{}

// Register adds a Provisioner factory under name (one of MemoryClassSpec.Provider's enum
// values). Call from cmd/main.go during startup — never from a package init() — matching
// pkg/backends.Register's own convention.
func Register(name string, f Factory) {
	registry[name] = f
}

// Get looks up a registered Provisioner factory by name.
func Get(name string) (Factory, bool) {
	f, ok := registry[name]
	return f, ok
}

// Names lists every registered provider name, for diagnostics and conformance testing.
func Names() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	return names
}

// ErrProvisioning is returned (wrapped) by a Provision call whose backend exists but is not
// serving yet — a KAITO RAGEngine pulling its image, say. The controller reports
// Provisioned=False/Provisioning and retries soon; it is not a failure.
var ErrProvisioning = errors.New("memory: provider is still provisioning")

// MCPTokenSecretName names a MemoryBinding's memory-mcp token Secret: the bearer memory-mcp
// requires on every call for that binding, created by the operator and read by memory-mcp.
func MCPTokenSecretName(binding string) string {
	return binding + "-memory-mcp-token"
}
