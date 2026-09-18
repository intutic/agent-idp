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
// shape pkg/backends and pkg/guardrails both already use (copied from pkg/backends, per the
// M20 plan). pgvector (pkg/memory/pgvector) is this milestone's reference implementation;
// milvus and kaito-rag register ProviderDeferred stubs (see ErrNotImplemented's doc) —
// deferred is not broken, matching ToolBinding's own spiffe-deferred precedent.
package memory

import (
	"context"
	"errors"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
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
	// consumers expect (pgvector: "dsn").
	Credential map[string][]byte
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
	Provision(ctx context.Context, class *platformv1alpha1.MemoryClass, mb *platformv1alpha1.MemoryBinding) (ProvisionResult, error)

	// Usage polls mb's own observed storage footprint. Safe to call on every reconcile
	// pass once provisioned.
	Usage(ctx context.Context, class *platformv1alpha1.MemoryClass, mb *platformv1alpha1.MemoryBinding) (Usage, error)

	// Deprovision reclaims mb's own schema/role (or collection) — called only when
	// class.Spec.ReclaimPolicy == MemoryReclaimPolicyDelete (Retain, the default, leaves
	// the data and never calls this). Idempotent: called repeatedly during MemoryBinding
	// deletion until it returns nil, matching backends.Backend.Teardown's own contract.
	Deprovision(ctx context.Context, class *platformv1alpha1.MemoryClass, mb *platformv1alpha1.MemoryBinding) error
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

// ErrNotImplemented is returned by every method of a ProviderDeferred stub (milvus,
// kaito-rag) — the controller maps it to Provisioned=Unknown/ProviderDeferred, never
// False, matching ToolBinding's own SpiffeDeferred idiom: deferred is not broken.
var ErrNotImplemented = errors.New("memory: provider not implemented")
