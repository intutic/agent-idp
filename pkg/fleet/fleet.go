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

// Package fleet builds Open Cluster Management objects (M23/D13) as minimal unstructured
// values, the same SSA discipline as pkg/kagent and pkg/gateway: a hub-side Placement selects
// managed clusters by ClusterClaim, and one ManifestWork per selected cluster carries a
// placed agent's object graph to that cluster's work agent, which applies it and feeds the
// spoke agent's status back through JSONPaths feedback rules.
//
// Verified against OCM v1.3.1 / open-cluster-management.io/api v1.3.0 sources:
//   - feedback JSONPaths are evaluated from the object root and must yield a scalar (string,
//     int64, bool) unless the spoke's RawFeedbackJsonString gate is on — so only phase, the
//     Ready condition's status, and the endpoint are fed back, never whole condition lists;
//   - a ManagedClusterSetBinding must be named after its clusterSet (enforced by the hub
//     webhook), and a Placement selects nothing without one in its own namespace;
//   - the spoke work agent can only apply platform.agentidp.io kinds once a ClusterRole
//     labelled open-cluster-management.io/aggregate-to-work=true grants them
//     (charts/agent-idp/templates/fleet/work-agent-rbac.yaml).
package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GVKs of the OCM kinds this package builds or reads.
const (
	clusterGroup = "cluster.open-cluster-management.io"
	workGroup    = "work.open-cluster-management.io"
)

var (
	PlacementGVK                = schema.GroupVersionKind{Group: clusterGroup, Version: "v1beta1", Kind: "Placement"}
	PlacementDecisionGVK        = schema.GroupVersionKind{Group: clusterGroup, Version: "v1beta1", Kind: "PlacementDecision"}
	ManagedClusterSetBindingGVK = schema.GroupVersionKind{Group: clusterGroup, Version: "v1beta2", Kind: "ManagedClusterSetBinding"}
	ManifestWorkGVK             = schema.GroupVersionKind{Group: workGroup, Version: "v1", Kind: "ManifestWork"}
	// ClusterClaimGVK is the spoke-side object a managed cluster declares its claims with; the
	// klusterlet syncs them into the hub's ManagedCluster status, where Placements select on
	// them. Served only where a klusterlet runs, never on a plain hub.
	ClusterClaimGVK = schema.GroupVersionKind{Group: clusterGroup, Version: "v1alpha1", Kind: "ClusterClaim"}
	// ManagedClusterGVK is the hub's record of a joined cluster; the FleetCluster reconciler
	// reads its availability and the ClusterClaims the klusterlet syncs into its status.
	ManagedClusterGVK = schema.GroupVersionKind{Group: clusterGroup, Version: "v1", Kind: "ManagedCluster"}
)

const (
	// PlacementLabel is the label OCM stamps on a Placement's PlacementDecisions.
	PlacementLabel = "cluster.open-cluster-management.io/placement"
	// JurisdictionClaim is the ClusterClaim a spoke declares its jurisdiction with (US, EU, ...),
	// matched against the owning tenant's residency.
	JurisdictionClaim = "jurisdiction.agentidp.io"
	// TenantClaim is the ClusterClaim a spoke declares itself reserved for one tenant with
	// (Tenant.spec.isolationMode=cluster). A cluster-isolated tenant's agents are placed only
	// onto clusters claiming its name; every other agent is placed only onto clusters with no
	// tenant claim at all. Both are platform-owned requirements — a user-written one is
	// denied at admission and replaced on the hub.
	TenantClaim = "tenant.agentidp.io"
	// RegionClaim is the ClusterClaim a spoke declares its region with.
	RegionClaim = "region.agentidp.io"

	// OperatorIn and OperatorDoesNotExist are the claimSelector operators this package renders.
	OperatorIn           = "In"
	OperatorDoesNotExist = "DoesNotExist"
)

// ClaimRequirement requires ClusterClaim Name to have one of Values (Operator In, the
// default), or to be absent (Operator DoesNotExist, Values ignored).
type ClaimRequirement struct {
	Name     string
	Values   []string
	Operator string
}

// TenantClaimRequirement is the requirement that places a cluster-isolated tenant's agents
// only onto clusters reserved for it.
func TenantClaimRequirement(tenant string) ClaimRequirement {
	return ClaimRequirement{Name: TenantClaim, Values: []string{tenant}}
}

// UnreservedClusterRequirement is the requirement that keeps every other agent off reserved
// clusters.
func UnreservedClusterRequirement() ClaimRequirement {
	return ClaimRequirement{Name: TenantClaim, Operator: OperatorDoesNotExist}
}

// PlacementName is the Placement name for an agent — in the agent's namespace.
func PlacementName(agentName string) string { return "ma-" + agentName }

// TenantPlacementName is the Placement name for a cluster-isolated tenant's reservation — in
// the operator's namespace, since a Tenant is cluster-scoped and a Placement is not.
func TenantPlacementName(tenantName string) string { return "tenant-" + tenantName }

// LocalTenantClaim reads which tenant, if any, THIS cluster declares itself reserved for: the
// value of its own tenant.agentidp.io ClusterClaim. Empty when the claim does not exist, or
// when the ClusterClaim kind is not served here at all — a hub without a klusterlet, or any
// cluster outside a fleet — so callers can treat "not a reserved cluster" uniformly.
func LocalTenantClaim(ctx context.Context, c client.Reader) (string, error) {
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(ClusterClaimGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: TenantClaim}, claim); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading ClusterClaim %s: %w", TenantClaim, err)
	}
	value, _, _ := unstructured.NestedString(claim.Object, "spec", "value")
	return value, nil
}

// ManagedClusterAvailable reports whether the hub accepted the cluster and its agent reports it
// available, with a short message naming what is missing when it is not.
func ManagedClusterAvailable(mc *unstructured.Unstructured) (bool, string) {
	if accepts, _, _ := unstructured.NestedBool(mc.Object, "spec", "hubAcceptsClient"); !accepts {
		return false, "the hub has not accepted the cluster (spec.hubAcceptsClient is false)"
	}
	conditions, _, _ := unstructured.NestedSlice(mc.Object, "status", "conditions")
	status := map[string]string{}
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok {
			t, _ := m["type"].(string)
			s, _ := m["status"].(string)
			status[t] = s
		}
	}
	for _, t := range []string{"HubAcceptedManagedCluster", "ManagedClusterJoined", "ManagedClusterConditionAvailable"} {
		if status[t] != "True" {
			return false, fmt.Sprintf("%s is %q", t, status[t])
		}
	}
	return true, "accepted, joined and available"
}

// ManagedClusterClaims returns the ClusterClaims the klusterlet synced into the ManagedCluster's
// status, by name. They are what the cluster says about itself.
func ManagedClusterClaims(mc *unstructured.Unstructured) map[string]string {
	claims, _, _ := unstructured.NestedSlice(mc.Object, "status", "clusterClaims")
	out := make(map[string]string, len(claims))
	for _, c := range claims {
		if m, ok := c.(map[string]any); ok {
			name, _ := m["name"].(string)
			value, _ := m["value"].(string)
			if name != "" {
				out[name] = value
			}
		}
	}
	return out
}

// WorkName is the ManifestWork name for a placed agent inside a cluster's namespace; the
// agent's namespace is part of it because every agent placed on a cluster shares that cluster
// namespace on the hub. Long names are shortened with a hash to stay a valid object name.
func WorkName(agentNamespace, agentName string) string {
	name := fmt.Sprintf("ma-%s-%s", agentNamespace, agentName)
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(agentNamespace + "/" + agentName))
	return name[:46] + "-" + hex.EncodeToString(sum[:])[:16]
}

// BuildClusterSetBinding binds clusterSet into namespace so Placements there can select from it.
func BuildClusterSetBinding(namespace, clusterSet string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ManagedClusterSetBindingGVK)
	u.SetName(clusterSet) // must equal spec.clusterSet
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedField(u.Object, clusterSet, "spec", "clusterSet")
	return u
}

// BuildPlacement selects numberOfClusters clusters from clusterSet whose claims satisfy every
// requirement — every matching cluster when numberOfClusters is 0. Requirements are sorted by
// name so the rendered object is deterministic.
func BuildPlacement(
	namespace, name, clusterSet string, numberOfClusters int32, requirements []ClaimRequirement,
) *unstructured.Unstructured {
	sorted := slices.SortedFunc(slices.Values(requirements), func(a, b ClaimRequirement) int {
		return strings.Compare(a.Name, b.Name)
	})
	expressions := make([]any, 0, len(sorted))
	for _, r := range sorted {
		expr := map[string]any{"key": r.Name, "operator": OperatorIn}
		if r.Operator != "" {
			expr["operator"] = r.Operator
		}
		if expr["operator"] != OperatorDoesNotExist {
			values := make([]any, len(r.Values))
			for i, v := range r.Values {
				values[i] = v
			}
			expr["values"] = values
		}
		expressions = append(expressions, expr)
	}

	spec := map[string]any{"clusterSets": []any{clusterSet}}
	if numberOfClusters > 0 {
		spec["numberOfClusters"] = int64(numberOfClusters)
	}
	if len(expressions) > 0 {
		spec["predicates"] = []any{map[string]any{
			"requiredClusterSelector": map[string]any{
				"claimSelector": map[string]any{"matchExpressions": expressions},
			},
		}}
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(PlacementGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

// DecidedClusters returns the sorted, de-duplicated cluster names across a Placement's
// PlacementDecisions (a Placement can have several decision objects).
func DecidedClusters(decisions []unstructured.Unstructured) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range decisions {
		entries, _, _ := unstructured.NestedSlice(d.Object, "status", "decisions")
		for _, e := range entries {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if name, _ := m["clusterName"].(string); name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Feedback names for the placed agent's fed-back fields.
const (
	FeedbackPhase    = "phase"
	FeedbackReady    = "ready"
	FeedbackEndpoint = "endpoint"
)

// AgentRef identifies the placed ManagedAgent manifest inside a ManifestWork.
type AgentRef struct {
	Namespace, Name string
}

// BuildManifestWork renders the ManifestWork carrying manifests to clusterName. The agent's
// manifest gets server-side-apply updates and JSONPaths feedback for phase/ready/endpoint.
// Namespaces and cluster-scoped Tenants in manifests are orphaned on delete — they may be
// shared with other placed agents on the same cluster — while everything else is removed with
// the work.
func BuildManifestWork(
	clusterName, name string, labels map[string]string, agent AgentRef, manifests []*unstructured.Unstructured,
) *unstructured.Unstructured {
	items := make([]any, len(manifests))
	var orphans []any
	for i, m := range manifests {
		items[i] = m.Object
		switch m.GetKind() {
		case "Namespace":
			orphans = append(orphans, map[string]any{"group": "", "resource": "namespaces", "name": m.GetName()})
		case "Tenant":
			orphans = append(orphans, map[string]any{
				"group": "platform.agentidp.io", "resource": "tenants", "name": m.GetName(),
			})
		}
	}

	spec := map[string]any{
		"workload": map[string]any{"manifests": items},
		"manifestConfigs": []any{map[string]any{
			"resourceIdentifier": map[string]any{
				"group": "platform.agentidp.io", "resource": "managedagents",
				"namespace": agent.Namespace, "name": agent.Name,
			},
			"updateStrategy": map[string]any{"type": "ServerSideApply", "serverSideApply": map[string]any{"force": true}},
			"feedbackRules": []any{map[string]any{
				"type": "JSONPaths",
				"jsonPaths": []any{
					map[string]any{"name": FeedbackPhase, "path": ".status.phase"},
					map[string]any{"name": FeedbackReady, "path": `.status.conditions[?(@.type=="Ready")].status`},
					map[string]any{"name": FeedbackEndpoint, "path": ".status.endpoint"},
				},
			}},
		}},
	}
	if len(orphans) > 0 {
		spec["deleteOption"] = map[string]any{
			"propagationPolicy":  "SelectivelyOrphan",
			"selectivelyOrphans": map[string]any{"orphaningRules": orphans},
		}
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ManifestWorkGVK)
	u.SetName(name)
	u.SetNamespace(clusterName)
	u.SetLabels(labels)
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

// WorkStatus is what a ManifestWork reports about its placed agent.
type WorkStatus struct {
	// Applied is true once the work agent applied the agent manifest.
	Applied                bool
	Phase, Ready, Endpoint string
}

// ReadWorkStatus extracts agent's applied state and fed-back fields from a live ManifestWork.
func ReadWorkStatus(work *unstructured.Unstructured, agent AgentRef) WorkStatus {
	var ws WorkStatus
	manifests, _, _ := unstructured.NestedSlice(work.Object, "status", "resourceStatus", "manifests")
	for _, raw := range manifests {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		resourceMeta, _ := m["resourceMeta"].(map[string]any)
		if resourceMeta["kind"] != "ManagedAgent" || resourceMeta["namespace"] != agent.Namespace || resourceMeta["name"] != agent.Name {
			continue
		}
		conditions, _ := m["conditions"].([]any)
		for _, c := range conditions {
			if cm, ok := c.(map[string]any); ok && cm["type"] == "Applied" && cm["status"] == "True" {
				ws.Applied = true
			}
		}
		values, _, _ := unstructured.NestedSlice(m, "statusFeedback", "values")
		for _, v := range values {
			vm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			value, _, _ := unstructured.NestedString(vm, "fieldValue", "string")
			switch vm["name"] {
			case FeedbackPhase:
				ws.Phase = value
			case FeedbackReady:
				ws.Ready = value
			case FeedbackEndpoint:
				ws.Endpoint = value
			}
		}
	}
	return ws
}
