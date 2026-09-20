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

package providerrouter

import (
	"fmt"
	"slices"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Jurisdiction identifiers, matching the ProviderPolicySpec.DeniedJurisdictions enum.
const (
	JurisdictionUS        = "US"
	JurisdictionEU        = "EU"
	JurisdictionPRC       = "PRC"
	JurisdictionInCluster = "in-cluster"
)

// providersByJurisdiction groups the compiled-in provider defaults by jurisdiction, so each
// provider identifier is written once — DefaultJurisdictions below is derived from this.
var providersByJurisdiction = map[string][]string{
	JurisdictionUS: {
		"openai", "anthropic", "google", "bedrock", "azure-openai", "cohere", "xai",
		"openrouter", "together", "fireworks", "groq", "deepinfra", "novita", "hyperbolic",
	},
	JurisdictionEU:        {"mistral"},
	JurisdictionInCluster: {"self-hosted"},
	// PRC-hosted API providers: distinct from self-hosting the same open weights, which
	// stays "in-cluster" — this is exactly the distinction the ProviderPolicy CEL rule and
	// the Evaluate function below exist to enforce.
	JurisdictionPRC: {
		"deepseek", "qwen", "glm", "kimi", "minimax",
		"doubao", "ernie", "hunyuan", "stepfun", "yi", "spark",
	},
}

// DefaultJurisdictions is the compiled-in provider -> jurisdiction table. LoadJurisdictions
// (residency.go) reads the operator's ConfigMap overlay on every check, so an edited entry
// takes effect on the next admission or reconcile; these defaults remain the fallback.
var DefaultJurisdictions = buildJurisdictions(providersByJurisdiction)

func buildJurisdictions(byJurisdiction map[string][]string) map[string]string {
	out := make(map[string]string)
	for jurisdiction, providers := range byJurisdiction {
		for _, p := range providers {
			out[p] = jurisdiction
		}
	}
	return out
}

// Decision is the outcome of evaluating a ModelRoute's preference list against a
// ProviderPolicy.
type Decision struct {
	// Allowed reports whether every entry in the route's preference list is permitted.
	Allowed bool
	// DeniedProvider names the first preference entry that failed evaluation, when
	// Allowed is false.
	DeniedProvider string
	// Reason is a human-readable explanation, suitable for a condition message or an
	// admission-denial error.
	Reason string
}

// Evaluate is the single, pure (no I/O) policy check used by BOTH the ManagedAgent/
// ModelRoute admission webhook (fail-closed, M3) and the provider router's runtime
// re-check (M7) — the two enforcement layers must never diverge, so they call this same
// function rather than maintaining parallel logic. It corresponds to LLD §4's
// validateModelRoute.
//
// Every entry in preference must be in pp's allowedProviders, and its jurisdiction (looked
// up in jurisdictions, falling back to DefaultJurisdictions when a provider is absent from
// a caller-supplied table) must not be in pp's deniedJurisdictions.
func Evaluate(preference []string, pp platformv1alpha1.ProviderPolicySpec, jurisdictions map[string]string) Decision {
	for _, p := range preference {
		if !slices.Contains(pp.AllowedProviders, p) {
			return Decision{
				Allowed:        false,
				DeniedProvider: p,
				Reason:         fmt.Sprintf("provider %q is not in this policy's allowedProviders", p),
			}
		}
		jur := lookupJurisdiction(p, jurisdictions)
		if jur != "" && slices.Contains(pp.DeniedJurisdictions, jur) {
			return Decision{
				Allowed:        false,
				DeniedProvider: p,
				Reason:         fmt.Sprintf("provider %q is jurisdiction %q, which this policy denies", p, jur),
			}
		}
	}
	return Decision{Allowed: true}
}
