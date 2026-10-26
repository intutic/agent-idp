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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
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
// An External agent (harness.type External) is checked first for where it runs itself: its
// harness.external.residency must satisfy the Tenant's (CheckExternalResidency), since every
// message a caller sends it leaves the platform for that jurisdiction. Its model, when it has
// one, is then checked like any agent's.
//
// A lookup failure is returned as an error, not a denial: the webhook denies on it (fail
// closed at admission), the controller retries it.
func CheckAgent(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent, systemNamespace string) (Decision, error) {
	if systemNamespace == "" {
		systemNamespace = DefaultSystemNamespace
	}
	table, err := LoadJurisdictions(ctx, c, systemNamespace)
	if err != nil {
		return Decision{}, err
	}

	tenantResidency, err := tenantResidencyOf(ctx, c, ma)
	if err != nil {
		return Decision{}, err
	}

	if ext := ma.Spec.Harness.External; ext != nil {
		if d := CheckExternalResidency(ext.Residency, tenantResidency); !d.Allowed {
			return d, nil
		}
	}

	var providers []string
	var policyResidency string
	switch {
	case ma.Spec.Model.ModelRouteRef != "":
		mr := &platformv1beta1.ModelRoute{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Spec.Model.ModelRouteRef}, mr); err != nil {
			return Decision{}, fmt.Errorf("resolving modelRouteRef %q: %w", ma.Spec.Model.ModelRouteRef, err)
		}
		pp := &platformv1beta1.ProviderPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: mr.Spec.ProviderPolicyRef}, pp); err != nil {
			return Decision{}, fmt.Errorf("resolving providerPolicyRef %q (from ModelRoute %q): %w", mr.Spec.ProviderPolicyRef, mr.Name, err)
		}
		if d := Evaluate(mr.Spec.Preference, pp.Spec, table); !d.Allowed {
			d.Reason = fmt.Sprintf("ProviderPolicy %q denies ModelRoute %q: %s", pp.Name, mr.Name, d.Reason)
			return d, nil
		}
		providers, policyResidency = mr.Spec.Preference, pp.Spec.DataResidency
	case ma.Spec.Model.Backend == platformv1beta1.ModelBackendExternalAPI && ma.Spec.Model.Provider != "":
		providers = []string{ma.Spec.Model.Provider}
	case ma.Spec.Model.Backend == platformv1beta1.ModelBackendVendor && ma.Spec.Model.Vendor != nil:
		// A vendor-hosted model's data goes to the vendor: it is the provider.
		providers = []string{ma.Spec.Model.Vendor.Name}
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
func AgentPlacementJurisdiction(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (string, error) {
	var tenantResidency, policyResidency string
	if ma.Spec.TenantRef != "" {
		tenant := &platformv1beta1.Tenant{}
		if err := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
			return "", fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
		}
		tenantResidency = tenant.Spec.Residency
	}
	pp, err := agentProviderPolicy(ctx, c, ma)
	if err != nil {
		return "", err
	}
	if pp != nil {
		policyResidency = pp.Spec.DataResidency
	}
	return PlacementJurisdiction(policyResidency, tenantResidency)
}

// AgentDeniedJurisdictions are the jurisdictions the ProviderPolicy of ma's ModelRoute denies
// (Fleet v2): a placed agent runs on no cluster in one, as it calls no provider hosted in one.
// None when the agent uses no ModelRoute.
func AgentDeniedJurisdictions(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) ([]string, error) {
	pp, err := agentProviderPolicy(ctx, c, ma)
	if err != nil || pp == nil {
		return nil, err
	}
	return pp.Spec.DeniedJurisdictions, nil
}

// agentProviderPolicy is the ProviderPolicy of ma's ModelRoute, or nil when it uses none.
func agentProviderPolicy(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.ProviderPolicy, error) {
	ref := ma.Spec.Model.ModelRouteRef
	if ref == "" {
		return nil, nil
	}
	mr := &platformv1beta1.ModelRoute{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref}, mr); err != nil {
		return nil, fmt.Errorf("resolving modelRouteRef %q: %w", ref, err)
	}
	pp := &platformv1beta1.ProviderPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: mr.Spec.ProviderPolicyRef}, pp); err != nil {
		return nil, fmt.Errorf("resolving providerPolicyRef %q: %w", mr.Spec.ProviderPolicyRef, err)
	}
	return pp, nil
}

// ExternalAgentResidency is CheckExternalResidency for an External agent against its own
// Tenant: what the gateway re-checks before it routes to the agent, since the Tenant's
// residency can change after admission. Any other agent is allowed.
func ExternalAgentResidency(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (Decision, error) {
	ext := ma.Spec.Harness.External
	if ext == nil {
		return Decision{Allowed: true}, nil
	}
	tenantResidency, err := tenantResidencyOf(ctx, c, ma)
	if err != nil {
		return Decision{}, err
	}
	return CheckExternalResidency(ext.Residency, tenantResidency), nil
}

func tenantResidencyOf(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (string, error) {
	if ma.Spec.TenantRef == "" {
		return "", nil
	}
	tenant := &platformv1beta1.Tenant{}
	if err := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
		return "", fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
	}
	return tenant.Spec.Residency, nil
}

// CheckExternalResidency reports whether an External agent declaring agentResidency may serve a
// Tenant whose residency is tenantResidency. An unconstrained tenant allows any agent; a regional
// one needs an agent declaring that region, so an agent that declares none cannot be verified
// and is denied; and "in-cluster" is never satisfied by an agent that runs off the platform.
func CheckExternalResidency(agentResidency, tenantResidency string) Decision {
	want := normalizeResidency(tenantResidency)
	switch got := normalizeResidency(agentResidency); {
	case want == "":
		return Decision{Allowed: true}
	case want == JurisdictionInCluster:
		return Decision{Reason: fmt.Sprintf("tenant residency %q keeps data in the cluster, and an External agent runs off the platform", tenantResidency)}
	case got == "":
		return Decision{Reason: fmt.Sprintf("the External agent declares no harness.external.residency, so tenant residency %q cannot be verified", tenantResidency)}
	case got != want:
		return Decision{Reason: fmt.Sprintf("the External agent runs in %s, which violates tenant residency %q", got, tenantResidency)}
	}
	return Decision{Allowed: true}
}
