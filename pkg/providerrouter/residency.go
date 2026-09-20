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
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// M23 commit 1: data residency for model providers. Before this, Tenant.spec.residency and
// ProviderPolicy.dataResidency were recorded but never read — an EU tenant could run an
// agent against a US-hosted provider. These functions are the one residency check used at
// admission (ManagedAgent/ModelRoute webhooks) and at runtime (the model facet), so the two
// enforcement points cannot disagree.

// ResidencyAny is ProviderPolicy.dataResidency's "no constraint" value.
const ResidencyAny = "any"

// normalizeResidency maps a residency to its jurisdiction spelling: "" and "any" mean
// unconstrained (returned as ""), "in-cluster" stays as-is, and anything else is upper-cased
// — Tenant.spec.residency is free-form, so "eu" and "EU" must mean the same thing.
func normalizeResidency(r string) string {
	r = strings.TrimSpace(r)
	switch {
	case r == "" || strings.EqualFold(r, ResidencyAny):
		return ""
	case strings.EqualFold(r, JurisdictionInCluster):
		return JurisdictionInCluster
	default:
		return strings.ToUpper(r)
	}
}

// EffectiveResidency combines a ProviderPolicy's dataResidency with the owning Tenant's
// residency into the single constraint to enforce. "in-cluster" is the strictest value and
// satisfies any regional residency (data that never leaves the cluster stays wherever the
// cluster is — placing the cluster is fleet placement's job). Two different regions conflict:
// no provider can satisfy both, so that is an error rather than a silent pick.
func EffectiveResidency(policyResidency, tenantResidency string) (string, error) {
	p, t := normalizeResidency(policyResidency), normalizeResidency(tenantResidency)
	switch {
	case p == "":
		return t, nil
	case t == "" || p == t:
		return p, nil
	case p == JurisdictionInCluster || t == JurisdictionInCluster:
		return JurisdictionInCluster, nil
	default:
		return "", fmt.Errorf("ProviderPolicy dataResidency %q conflicts with tenant residency %q", policyResidency, tenantResidency)
	}
}

// CheckResidency reports whether every provider satisfies residency. In-cluster providers
// always do. Under a regional residency a provider must be hosted in exactly that
// jurisdiction; a provider missing from the jurisdiction table is denied, since its data
// location is unknown. An empty residency allows everything.
func CheckResidency(providers []string, residency string, jurisdictions map[string]string) Decision {
	residency = normalizeResidency(residency)
	if residency == "" {
		return Decision{Allowed: true}
	}
	for _, p := range providers {
		jur := lookupJurisdiction(p, jurisdictions)
		switch {
		case jur == JurisdictionInCluster:
			continue
		case jur == "":
			return Decision{DeniedProvider: p,
				Reason: fmt.Sprintf("provider %q has no known jurisdiction, so residency %q cannot be verified", p, residency)}
		case jur != residency:
			return Decision{DeniedProvider: p,
				Reason: fmt.Sprintf("provider %q is hosted in %s, which violates data residency %q", p, jur, residency)}
		}
	}
	return Decision{Allowed: true}
}

func lookupJurisdiction(provider string, jurisdictions map[string]string) string {
	if jur, ok := jurisdictions[provider]; ok {
		return jur
	}
	return DefaultJurisdictions[provider]
}

// JurisdictionsConfigMap is the operator-namespace ConfigMap overriding and extending
// DefaultJurisdictions: each data key is a provider identifier, each value its jurisdiction.
const JurisdictionsConfigMap = "agentidp-provider-jurisdictions"

// validJurisdictions are the values a JurisdictionsConfigMap entry may take — the
// ProviderPolicy deniedJurisdictions enum plus in-cluster.
var validJurisdictions = map[string]bool{
	JurisdictionUS: true, JurisdictionEU: true, JurisdictionPRC: true, "RU": true, JurisdictionInCluster: true,
}

// LoadJurisdictions reads JurisdictionsConfigMap from namespace. A missing ConfigMap yields
// nil (Evaluate/CheckResidency then use DefaultJurisdictions). An entry with an unknown
// jurisdiction is an error: callers fail closed rather than guess where a provider is hosted.
func LoadJurisdictions(ctx context.Context, c client.Reader, namespace string) (map[string]string, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: JurisdictionsConfigMap}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading %s/%s: %w", namespace, JurisdictionsConfigMap, err)
	}
	table := make(map[string]string, len(cm.Data))
	for provider, jur := range cm.Data {
		if !validJurisdictions[jur] {
			return nil, fmt.Errorf("%s/%s: provider %q has invalid jurisdiction %q", namespace, JurisdictionsConfigMap, provider, jur)
		}
		table[provider] = jur
	}
	return table, nil
}

// PlacementJurisdiction is the cluster jurisdiction a tenant's agents must be placed in
// (fleet placement, M23). It differs from EffectiveResidency on purpose: for a model provider
// "in-cluster" is the strictest residency, but it says nothing about where the cluster is —
// an EU tenant whose ProviderPolicy requires in-cluster inference still needs an EU cluster.
// Only regional values constrain placement; two different regions conflict.
func PlacementJurisdiction(policyResidency, tenantResidency string) (string, error) {
	var region string
	for _, r := range []string{normalizeResidency(policyResidency), normalizeResidency(tenantResidency)} {
		if r == "" || r == JurisdictionInCluster {
			continue
		}
		if region != "" && region != r {
			return "", fmt.Errorf("ProviderPolicy dataResidency %q conflicts with tenant residency %q", policyResidency, tenantResidency)
		}
		region = r
	}
	return region, nil
}
