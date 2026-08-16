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

// Package backends defines the ModelBackend interface implemented by each of the
// ManagedAgent.spec.model.backend values (ExternalAPI, VLLM, SGLang, Ollama), plus the
// registry used to look one up by name. Concrete implementations land in later milestones:
// M4 (external, wrapping kagent ModelConfig), M8 (vllmpool and vllmstandalone).
package backends

import (
	"context"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Status reports one ModelBackend implementation's reconcile outcome.
type Status struct {
	// Endpoint is the in-cluster, OpenAI-compatible address this backend resolved to,
	// once ready.
	Endpoint string
	// Ready reports whether the backend is currently serving requests.
	Ready bool
	// Reason is a machine-readable condition reason when Ready is false.
	Reason string
}

// Backend implements one ManagedAgent.spec.model.backend value.
type Backend interface {
	// Reconcile drives this backend's child resources toward the desired state
	// described by ma.Spec.Model.
	Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (Status, error)

	// Endpoint returns the in-cluster address this agent should send model requests to.
	// Only valid once Reconcile has reported Ready.
	Endpoint(ma *platformv1alpha1.ManagedAgent) (string, error)

	// SupportsLoRA reports whether this backend can multiplex per-tenant LoRA adapters
	// onto a shared base model.
	SupportsLoRA() bool

	// Teardown removes any resources this backend owns for ma. Idempotent: called
	// repeatedly during ManagedAgent deletion until it returns nil.
	Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error
}

// Factory constructs a Backend implementation.
type Factory func() Backend

var registry = map[string]Factory{}

// Register adds a Backend factory under name (one of the ManagedAgent.spec.model.backend
// enum values). Call from cmd/main.go during startup — never from a package init() — so
// registration stays explicit, testable, and trimmable per deployment mode.
func Register(name string, f Factory) {
	registry[name] = f
}

// Get looks up a registered Backend factory by name.
func Get(name string) (Factory, bool) {
	f, ok := registry[name]
	return f, ok
}

// Names lists every registered backend name, for diagnostics and conformance testing.
func Names() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	return names
}
