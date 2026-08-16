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

// Package providerrouter defines the ProviderRouter interface, its shared (admission +
// runtime) policy-evaluation core (policy.go), and the registry used to select an
// implementation. The concrete implementation (M7) wraps a LiteLLM proxy deployment: a Go
// control-plane client syncs ProviderPolicy/ModelRoute/virtual-key state into LiteLLM's
// management API, while Route below re-checks policy at request time using the same
// Evaluate function the admission webhook calls.
package providerrouter

import (
	"context"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Request describes one model request to be routed.
type Request struct {
	// TenantID identifies the requesting tenant, for budget/spend attribution.
	TenantID string
	// AgentID identifies the requesting ManagedAgent.
	AgentID string
}

// Endpoint is a resolved routing target.
type Endpoint struct {
	// URL is the in-cluster, OpenAI-compatible address to send the request to.
	URL string
	// Provider is the provider identifier this endpoint resolved to (after fallback).
	Provider string
}

// Router implements request-time model routing: preference-ordered selection, budget
// enforcement, and failover across a ModelRoute's preference list, constrained by a
// ProviderPolicy (LLD §3's ProviderRouter interface).
type Router interface {
	// Route resolves req against mr and pp, applying budgets and failover, and returns
	// the endpoint to send the request to.
	Route(ctx context.Context, mr platformv1alpha1.ModelRouteSpec, pp platformv1alpha1.ProviderPolicySpec,
		req Request) (Endpoint, error)
}

// Factory constructs a Router implementation.
type Factory func() Router

var registry = map[string]Factory{}

// Register adds a Router factory under name. Call from cmd/main.go during startup — never
// from a package init().
func Register(name string, f Factory) {
	registry[name] = f
}

// Get looks up a registered Router factory by name.
func Get(name string) (Factory, bool) {
	f, ok := registry[name]
	return f, ok
}
