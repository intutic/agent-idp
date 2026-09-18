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
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// DefaultSystemNamespace is where JurisdictionsConfigMap lives when a caller doesn't say —
// the operator's install namespace, matching internal/controller's defaultSystemNamespace.
const DefaultSystemNamespace = "agentidp-system"

// CheckAgent is the provider policy and residency check for one ManagedAgent, shared by the
// ManagedAgent validating webhook and the model facet's runtime re-check. It resolves the
// providers the agent may call (its ModelRoute's preference list, else its ExternalAPI
// provider), the residency to enforce (the ModelRoute's ProviderPolicy dataResidency combined
// with the owning Tenant's residency), and the jurisdiction table (JurisdictionsConfigMap over
// DefaultJurisdictions), then applies Evaluate and CheckResidency.
//
// A lookup failure is returned as an error, not a denial: the webhook denies on it (fail
// closed at admission), the controller retries it.
func CheckAgent(ctx context.Context, c client.Reader, ma *platformv1alpha1.ManagedAgent, systemNamespace string) (Decision, error) {
	if systemNamespace == "" {
		systemNamespace = DefaultSystemNamespace
	}
	table, err := LoadJurisdictions(ctx, c, systemNamespace)
	if err != nil {
		return Decision{}, err
	}

	var tenantResidency string
	if ma.Spec.TenantRef != "" {
		tenant := &platformv1alpha1.Tenant{}
		if err := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
			return Decision{}, fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
		}
		tenantResidency = tenant.Spec.Residency
	}

	var providers []string
	var policyResidency string
	switch {
	case ma.Spec.Model.ModelRouteRef != "":
		mr := &platformv1alpha1.ModelRoute{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Spec.Model.ModelRouteRef}, mr); err != nil {
			return Decision{}, fmt.Errorf("resolving modelRouteRef %q: %w", ma.Spec.Model.ModelRouteRef, err)
		}
		pp := &platformv1alpha1.ProviderPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: mr.Spec.ProviderPolicyRef}, pp); err != nil {
			return Decision{}, fmt.Errorf("resolving providerPolicyRef %q (from ModelRoute %q): %w", mr.Spec.ProviderPolicyRef, mr.Name, err)
		}
		if d := Evaluate(mr.Spec.Preference, pp.Spec, table); !d.Allowed {
			d.Reason = fmt.Sprintf("ProviderPolicy %q denies ModelRoute %q: %s", pp.Name, mr.Name, d.Reason)
			return d, nil
		}
		providers, policyResidency = mr.Spec.Preference, pp.Spec.DataResidency
	case ma.Spec.Model.Backend == platformv1alpha1.ModelBackendExternalAPI && ma.Spec.Model.Provider != "":
		providers = []string{ma.Spec.Model.Provider}
	default:
		// Self-hosted backends (ModelPool/vLLM/...) keep inference in-cluster.
		return Decision{Allowed: true}, nil
	}

	residency, err := EffectiveResidency(policyResidency, tenantResidency)
	if err != nil {
		return Decision{Reason: err.Error()}, nil
	}
	return CheckResidency(providers, residency, table), nil
}

// AgentPlacementJurisdiction is the cluster jurisdiction a placed agent must run in (M23): its
// Tenant's residency combined, through PlacementJurisdiction, with the dataResidency of the
// ProviderPolicy its ModelRoute uses. Shared by the ManagedAgent webhook and the hub's
// placement reconcile.
func AgentPlacementJurisdiction(ctx context.Context, c client.Reader, ma *platformv1alpha1.ManagedAgent) (string, error) {
	var tenantResidency, policyResidency string
	if ma.Spec.TenantRef != "" {
		tenant := &platformv1alpha1.Tenant{}
		if err := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
			return "", fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
		}
		tenantResidency = tenant.Spec.Residency
	}
	if ref := ma.Spec.Model.ModelRouteRef; ref != "" {
		mr := &platformv1alpha1.ModelRoute{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref}, mr); err != nil {
			return "", fmt.Errorf("resolving modelRouteRef %q: %w", ref, err)
		}
		pp := &platformv1alpha1.ProviderPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: mr.Spec.ProviderPolicyRef}, pp); err != nil {
			return "", fmt.Errorf("resolving providerPolicyRef %q: %w", mr.Spec.ProviderPolicyRef, err)
		}
		policyResidency = pp.Spec.DataResidency
	}
	return PlacementJurisdiction(policyResidency, tenantResidency)
}
