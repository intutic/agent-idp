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

package fleet

// Karmada delivery (Fleet v2 F4), verified against Karmada v1.19.0 sources. Karmada runs its own
// control plane (karmada-apiserver): the hub writes resource templates there and Karmada syncs
// them to member clusters, as it is told by propagation policies. The hub's scheduler decides the
// clusters; a policy here only names them.
//
//   - A namespaced PropagationPolicy per placed agent selects its ManagedAgent template, names
//     the chosen clusters exactly, and has propagateDeps on: the namespaced objects the agent
//     needs travel as its dependencies (a ResourceInterpreterCustomization reads them from the
//     template's DependenciesAnnotation), and Karmada itself unions them when several agents
//     share one.
//   - Karmada follows dependencies only within a namespace, so the cluster-scoped Tenant gets a
//     ClusterPropagationPolicy of its own, whose clusters are the union of every placed agent's.
//     Each agent records its share in an annotation; the union is recomputed from them, under the
//     policy's resourceVersion, so concurrent agents cannot drop each other's clusters.
//   - Namespaces are synced to every member by Karmada's namespace controller.
//   - An empty clusterNames selects every cluster, so a policy is never written without one; an
//     agent placed on no Karmada cluster has its policy deleted instead.
//   - Status: the agent's ResourceBinding (<name>-managedagent) carries each member's copy's
//     whole status in status.aggregatedStatus.

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	KarmadaClusterGVK                  = schema.GroupVersionKind{Group: "cluster.karmada.io", Version: "v1alpha1", Kind: "Cluster"}
	KarmadaPropagationPolicyGVK        = schema.GroupVersionKind{Group: "policy.karmada.io", Version: "v1alpha1", Kind: "PropagationPolicy"}
	KarmadaClusterPropagationPolicyGVK = schema.GroupVersionKind{Group: "policy.karmada.io", Version: "v1alpha1", Kind: "ClusterPropagationPolicy"}
	KarmadaResourceBindingGVK          = schema.GroupVersionKind{Group: "work.karmada.io", Version: "v1alpha2", Kind: "ResourceBinding"}
	KarmadaInterpreterCustomizationGVK = schema.GroupVersionKind{Group: "config.karmada.io", Version: "v1alpha1", Kind: "ResourceInterpreterCustomization"}
)

const (
	// DependenciesAnnotation on a ManagedAgent template lists the namespaced platform objects it
	// needs, "Kind/name" separated by ";".
	DependenciesAnnotation = "fleet.agentidp.io/dependencies"
	// TenantShareAnnotationPrefix + an agent's UID holds that agent's Karmada clusters
	// (comma-separated) on its tenant's ClusterPropagationPolicy.
	TenantShareAnnotationPrefix = "share.fleet.agentidp.io/"
	// KarmadaSyncModePull is the only mode accepted: the member's agent pulls, and the control
	// plane holds no credential for it.
	KarmadaSyncModePull = "Pull"
	platformAPIVersion  = "platform.agentidp.io/v1beta1"
)

// KarmadaClusterReady reports whether a Karmada Cluster's Ready condition is True, with its
// message otherwise.
func KarmadaClusterReady(c *unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(c.Object, "status", "conditions")
	for _, item := range conditions {
		m, _ := item.(map[string]any)
		if m["type"] == "Ready" {
			if m["status"] == "True" {
				return true, "Ready"
			}
			msg, _ := m["message"].(string)
			return false, fmt.Sprintf("Ready is %v: %s", m["status"], msg)
		}
	}
	return false, "no Ready condition yet"
}

// KarmadaClusterSyncMode returns a Karmada Cluster's spec.syncMode (Push or Pull).
func KarmadaClusterSyncMode(c *unstructured.Unstructured) string {
	mode, _, _ := unstructured.NestedString(c.Object, "spec", "syncMode")
	return mode
}

// KarmadaClusterReported is what a Karmada member says about itself: spec.region, set by its
// agent at registration, and the jurisdiction and tenant labels, if any.
func KarmadaClusterReported(c *unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	if region, _, _ := unstructured.NestedString(c.Object, "spec", "region"); region != "" {
		out[RegionClaim] = region
	}
	for _, key := range []string{JurisdictionClaim, TenantClaim} {
		if v, ok := c.GetLabels()[key]; ok {
			out[key] = v
		}
	}
	return out
}

// AgentPolicyName is the PropagationPolicy of a placed agent, in the agent's namespace.
func AgentPolicyName(agentName string) string { return "ma-" + agentName }

// TenantPolicyName is the ClusterPropagationPolicy of a tenant's Tenant object.
func TenantPolicyName(tenant string) string { return "agentidp-tenant-" + tenant }

// AgentBindingName is the ResourceBinding Karmada creates for a ManagedAgent template.
func AgentBindingName(agentName string) string { return strings.ToLower(agentName + "-managedagent") }

// BuildAgentPropagationPolicy propagates the ManagedAgent template namespace/name, with its
// dependencies, to exactly clusters. clusters must not be empty: Karmada reads an empty list as
// every cluster.
func BuildAgentPropagationPolicy(namespace, name string, clusters []string, labels map[string]string) (*unstructured.Unstructured, error) {
	if len(clusters) == 0 {
		return nil, fmt.Errorf("propagation policy for %s/%s needs at least one cluster", namespace, name)
	}
	names := make([]any, 0, len(clusters))
	for _, c := range slices.Sorted(slices.Values(clusters)) {
		names = append(names, c)
	}
	pp := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"resourceSelectors": []any{map[string]any{"apiVersion": platformAPIVersion, "kind": "ManagedAgent", "name": name, "namespace": namespace}},
		"propagateDeps":     true,
		"placement":         map[string]any{"clusterAffinity": map[string]any{"clusterNames": names}},
	}}}
	pp.SetGroupVersionKind(KarmadaPropagationPolicyGVK)
	pp.SetNamespace(namespace)
	pp.SetName(AgentPolicyName(name))
	pp.SetLabels(labels)
	return pp, nil
}

// TenantShares reads every agent's share of a tenant's ClusterPropagationPolicy, by agent UID.
func TenantShares(policy *unstructured.Unstructured) map[string][]string {
	shares := map[string][]string{}
	for k, v := range policy.GetAnnotations() {
		if uid, ok := strings.CutPrefix(k, TenantShareAnnotationPrefix); ok && v != "" {
			shares[uid] = strings.Split(v, ",")
		}
	}
	return shares
}

// SetTenantShare records one agent's clusters on a tenant's ClusterPropagationPolicy (an empty
// list removes the share) and recomputes its clusterNames as the union of every share. It reports
// whether any share remains; with none, the policy must be deleted rather than updated.
func SetTenantShare(policy *unstructured.Unstructured, tenant, agentUID string, clusters []string) bool {
	annotations := policy.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if len(clusters) == 0 {
		delete(annotations, TenantShareAnnotationPrefix+agentUID)
	} else {
		annotations[TenantShareAnnotationPrefix+agentUID] = strings.Join(slices.Sorted(slices.Values(clusters)), ",")
	}
	policy.SetAnnotations(annotations)
	union := map[string]bool{}
	for _, cs := range TenantShares(policy) {
		for _, c := range cs {
			union[c] = true
		}
	}
	if len(union) == 0 {
		return false
	}
	names := make([]any, 0, len(union))
	for _, c := range slices.Sorted(func(yield func(string) bool) {
		for c := range union {
			if !yield(c) {
				return
			}
		}
	}) {
		names = append(names, c)
	}
	policy.SetGroupVersionKind(KarmadaClusterPropagationPolicyGVK)
	policy.SetName(TenantPolicyName(tenant))
	_ = unstructured.SetNestedField(policy.Object, []any{
		map[string]any{"apiVersion": platformAPIVersion, "kind": "Tenant", "name": tenant},
	}, "spec", "resourceSelectors")
	_ = unstructured.SetNestedField(policy.Object, map[string]any{"clusterNames": names}, "spec", "placement", "clusterAffinity")
	return true
}

// DependenciesValue renders the DependenciesAnnotation for the namespaced platform objects an
// agent needs, as "Kind/name".
func DependenciesValue(deps []string) string {
	return strings.Join(slices.Sorted(slices.Values(deps)), ";")
}

// managedAgentDependenciesLua returns the objects named in DependenciesAnnotation as the
// template's dependencies, in its own namespace. Karmada's Lua runtime has its safe string
// library (gmatch) and no other.
const managedAgentDependenciesLua = `function GetDependencies(desiredObj)
  refs = {}
  if desiredObj.metadata.annotations == nil then
    return refs
  end
  local listed = desiredObj.metadata.annotations["` + DependenciesAnnotation + `"]
  if listed == nil or listed == '' then
    return refs
  end
  local idx = 1
  for entry in string.gmatch(listed, "[^;]+") do
    for kind, name in string.gmatch(entry, "([^/]+)/(.+)") do
      refs[idx] = {apiVersion = '` + platformAPIVersion + `', kind = kind, name = name, namespace = desiredObj.metadata.namespace}
      idx = idx + 1
    end
  end
  return refs
end`

// managedAgentHealthLua reports a member copy healthy when its Ready condition is True, so
// Karmada's own view of the agent (ResourceBinding aggregatedStatus[].health) agrees with the
// hub's. No Retain: a member's operator writes only status, which Karmada reflects and never
// overwrites.
const managedAgentHealthLua = `function InterpretHealth(observedObj)
  if observedObj.status == nil or observedObj.status.conditions == nil then
    return false
  end
  for _, c in ipairs(observedObj.status.conditions) do
    if c.type == 'Ready' then
      return c.status == 'True'
    end
  end
  return false
end`

// BuildManagedAgentInterpreter is the ResourceInterpreterCustomization that tells Karmada a
// ManagedAgent template's dependencies and how to judge a member copy's health.
func BuildManagedAgentInterpreter() *unstructured.Unstructured {
	ric := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"target": map[string]any{"apiVersion": platformAPIVersion, "kind": "ManagedAgent"},
		"customizations": map[string]any{
			"dependencyInterpretation": map[string]any{"luaScript": managedAgentDependenciesLua},
			"healthInterpretation":     map[string]any{"luaScript": managedAgentHealthLua},
		},
	}}}
	ric.SetGroupVersionKind(KarmadaInterpreterCustomizationGVK)
	ric.SetName("agentidp-managedagent")
	return ric
}

// KarmadaMemberStatus is one member cluster's copy of a placed agent, from its ResourceBinding.
type KarmadaMemberStatus struct {
	Applied bool
	// Status is the member copy's whole status, as Karmada reflected it.
	Status map[string]any
}

// ReadBindingStatus returns each member's entry in a ResourceBinding's aggregatedStatus, by
// cluster name.
func ReadBindingStatus(binding *unstructured.Unstructured) map[string]KarmadaMemberStatus {
	items, _, _ := unstructured.NestedSlice(binding.Object, "status", "aggregatedStatus")
	out := make(map[string]KarmadaMemberStatus, len(items))
	for _, item := range items {
		m, _ := item.(map[string]any)
		name, _ := m["clusterName"].(string)
		if name == "" {
			continue
		}
		applied, _ := m["applied"].(bool)
		status, _ := m["status"].(map[string]any)
		out[name] = KarmadaMemberStatus{Applied: applied, Status: status}
	}
	return out
}

// KarmadaReportedOperatorVersion is the operator version the members report through a
// ResourceBinding of a placed ManagedAgent, by cluster name: each member copy's
// status.operatorVersion, as Karmada reflected it.
func KarmadaReportedOperatorVersion(binding *unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	for cluster, member := range ReadBindingStatus(binding) {
		if v, _ := member.Status["operatorVersion"].(string); v != "" {
			out[cluster] = v
		}
	}
	return out
}
