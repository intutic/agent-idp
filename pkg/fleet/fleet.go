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

// Package fleet builds and reads Open Cluster Management objects as minimal unstructured values,
// the same SSA discipline as pkg/kagent and pkg/gateway. Since Fleet v2 the hub decides placement
// itself from its FleetCluster records; OCM only delivers: one ManifestWork per chosen cluster
// carries a placed agent's object graph to that cluster's work agent, which applies it and feeds
// the spoke agent's status back through JSONPaths feedback rules. The ManagedCluster is read for
// its availability and the ClusterClaims a spoke declares, which are compared, never obeyed.
//
// Verified against OCM v1.4.0 / open-cluster-management.io/api v1.4.0 sources:
//   - feedback JSONPaths are evaluated from the object root and must yield a scalar (string,
//     int64, bool) unless the spoke's RawFeedbackJsonString gate is on — so only phase, the
//     Ready condition's status, and the endpoint are fed back, never whole condition lists;
//   - an accepted spoke may update its own ManagedCluster, labels included, except the
//     clusterset label and hubAcceptsClient, which OCM's admission reserves to the hub;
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
	// PlacementGVK is OCM's Placement, which releases before Fleet v2 created per placed agent
	// and per cluster-isolated tenant; the operator only deletes it now.
	PlacementGVK    = schema.GroupVersionKind{Group: clusterGroup, Version: "v1beta1", Kind: "Placement"}
	ManifestWorkGVK = schema.GroupVersionKind{Group: workGroup, Version: "v1", Kind: "ManifestWork"}
	// ClusterClaimGVK is the spoke-side object a managed cluster declares its claims with; the
	// klusterlet syncs them into the hub's ManagedCluster status, where Placements select on
	// them. Served only where a klusterlet runs, never on a plain hub.
	ClusterClaimGVK = schema.GroupVersionKind{Group: clusterGroup, Version: "v1alpha1", Kind: "ClusterClaim"}
	// ManagedClusterGVK is the hub's record of a joined cluster; the FleetCluster reconciler
	// reads its availability and the ClusterClaims the klusterlet syncs into its status.
	ManagedClusterGVK = schema.GroupVersionKind{Group: clusterGroup, Version: "v1", Kind: "ManagedCluster"}
)

const (
	// ClusterSetLabel is the hub-assigned label naming a ManagedCluster's ManagedClusterSet.
	ClusterSetLabel = "cluster.open-cluster-management.io/clusterset"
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
	// OperatorVersionClaim is the ClusterClaim an OCM member's operator declares its own version
	// with, so the hub knows it before any agent is placed there.
	OperatorVersionClaim = "operator-version.agentidp.io"
	// SandboxClassesClaim is the ClusterClaim an OCM member's operator declares the SandboxClasses
	// Ready there with (SandboxClassesClaimValue), compared with the classes its FleetCluster asserts.
	SandboxClassesClaim = "sandbox-classes.agentidp.io"
)

// A ClusterClaim's value is 1 to 1024 characters. A member with no Ready class claims noClasses
// (not an object name). A list that does not fit one claim goes on in the next
// (SandboxClassesClaimName), each but the last ending in truncatedClasses; past
// MaxSandboxClassesClaims the last one ends in it too, and the list reads as incomplete.
const (
	noClasses        = "-"
	truncatedClasses = "..."
	maxClaimValue    = 1024
	// MaxSandboxClassesClaims bounds the claims the list takes: OCM syncs at most 20 custom
	// claims a cluster, and the other agentidp.io claims take four.
	MaxSandboxClassesClaims = 5
)

// SandboxClassesClaimName is the name of the i-th claim of the Ready-classes list.
func SandboxClassesClaimName(i int) string {
	if i == 0 {
		return SandboxClassesClaim
	}
	return fmt.Sprintf("sandbox-classes-%d.agentidp.io", i)
}

// SandboxClassesClaimValues are the claim values for the classes Ready on a member: their names,
// sorted and comma-separated, over as many claims (SandboxClassesClaimName) as they need.
func SandboxClassesClaimValues(classes []string) []string {
	if len(classes) == 0 {
		return []string{noClasses}
	}
	var values []string
	var b strings.Builder
	for _, c := range slices.Sorted(slices.Values(classes)) {
		if b.Len() > 0 && b.Len()+len(","+c) > maxClaimValue-len(","+truncatedClasses) {
			b.WriteString("," + truncatedClasses)
			values = append(values, b.String())
			b.Reset()
			if len(values) == MaxSandboxClassesClaims {
				return values
			}
		}
		if b.Len() > 0 {
			b.WriteString(",")
		}
		b.WriteString(c)
	}
	return append(values, b.String())
}

// ParseSandboxClassesClaims reads the Ready-classes list from a member's claims: the classes,
// whether the member claims them at all, and whether the list is complete (an incomplete one
// cannot say a class is missing).
func ParseSandboxClassesClaims(claims map[string]string) (classes []string, claimed, complete bool) {
	for i := range MaxSandboxClassesClaims {
		value, ok := claims[SandboxClassesClaimName(i)]
		if !ok {
			return classes, i > 0, false
		}
		if value == noClasses {
			return nil, true, true
		}
		more := false
		for c := range strings.SplitSeq(value, ",") {
			switch {
			case c == truncatedClasses:
				more = true
			case c != "":
				classes = append(classes, c)
			}
		}
		if !more {
			return classes, true, true
		}
	}
	return classes, true, false
}

// PlacementName is the name of an agent's pre-Fleet-v2 Placement, in the agent's namespace.
func PlacementName(agentName string) string { return "ma-" + agentName }

// TenantPlacementName is the name of a tenant's pre-Fleet-v2 reservation Placement — in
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

// The status reporter add-on (Fleet v2 F3). Each spoke's operator reports its placed agents' full
// status to the hub as PlacedAgentReports in its own cluster namespace, through a hub kubeconfig
// OCM's add-on registration issues: a template add-on whose only manifest tells the spoke its
// cluster name, and whose registration binds ReporterClusterRole in that cluster's namespace and
// nowhere else. The hub holds no spoke credential; each spoke can write only its own reports.
const (
	ReporterAddonName = "agentidp-fleet-reporter"
	// ReporterClusterRole is what a reporter may do in its cluster namespace on the hub; the chart
	// renders it.
	ReporterClusterRole = "agentidp-fleet-reporter"
	// ReporterConfigMap is the spoke-side ConfigMap naming the cluster (clusterName).
	ReporterConfigMap = ReporterAddonName
	// ReporterHubKubeconfigSecret is the spoke-side Secret OCM's registration writes (kubeconfig,
	// tls.crt, tls.key) into the add-on's install namespace.
	ReporterHubKubeconfigSecret = ReporterAddonName + "-hub-kubeconfig"
)

const addonGroup = "addon.open-cluster-management.io"

var (
	ClusterManagementAddOnGVK = schema.GroupVersionKind{Group: addonGroup, Version: "v1alpha1", Kind: "ClusterManagementAddOn"}
	AddOnTemplateGVK          = schema.GroupVersionKind{Group: addonGroup, Version: "v1alpha1", Kind: "AddOnTemplate"}
	AddOnDeploymentConfigGVK  = schema.GroupVersionKind{Group: addonGroup, Version: "v1alpha1", Kind: "AddOnDeploymentConfig"}
	ManagedClusterAddOnGVK    = schema.GroupVersionKind{Group: addonGroup, Version: "v1alpha1", Kind: "ManagedClusterAddOn"}
)

// BuildReporterAddon renders the hub-wide objects of the reporter add-on: its
// ClusterManagementAddOn (installed per cluster by hand, i.e. by the FleetCluster reconciler),
// its AddOnTemplate, and the AddOnDeploymentConfig that installs it into installNamespace, the
// namespace the spoke's operator runs in.
func BuildReporterAddon(installNamespace string) []*unstructured.Unstructured {
	cma := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"addOnMeta": map[string]any{"displayName": "Agent-IDP fleet status reporter",
				"description": "Lets a member cluster report its placed agents' status to the hub."},
			"installStrategy": map[string]any{"type": "Manual"},
			"supportedConfigs": []any{
				map[string]any{"group": addonGroup, "resource": "addontemplates",
					"defaultConfig": map[string]any{"name": ReporterAddonName}},
				map[string]any{"group": addonGroup, "resource": "addondeploymentconfigs",
					"defaultConfig": map[string]any{"name": ReporterAddonName, "namespace": installNamespace}},
			},
		},
	}}
	cma.SetGroupVersionKind(ClusterManagementAddOnGVK)
	cma.SetName(ReporterAddonName)

	template := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"addonName": ReporterAddonName,
			"agentSpec": map[string]any{"workload": map[string]any{"manifests": []any{
				map[string]any{
					"apiVersion": "v1", "kind": "ConfigMap",
					// A concrete namespace: the CRD validates it as a name, and OCM's namespace
					// decorator rewrites it to the add-on's install namespace anyway.
					"metadata": map[string]any{"name": ReporterConfigMap, "namespace": installNamespace},
					"data":     map[string]any{"clusterName": "{{CLUSTER_NAME}}"},
				},
			}}},
			"registration": []any{map[string]any{
				"type": "KubeClient",
				"kubeClient": map[string]any{"hubPermissions": []any{map[string]any{
					"type": "CurrentCluster", "currentCluster": map[string]any{"clusterRoleName": ReporterClusterRole},
				}}},
			}},
		},
	}}
	template.SetGroupVersionKind(AddOnTemplateGVK)
	template.SetName(ReporterAddonName)

	adc := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"agentInstallNamespace": installNamespace},
	}}
	adc.SetGroupVersionKind(AddOnDeploymentConfigGVK)
	adc.SetNamespace(installNamespace)
	adc.SetName(ReporterAddonName)
	return []*unstructured.Unstructured{cma, template, adc}
}

// BuildReporterClusterAddon enables the reporter add-on on one managed cluster.
func BuildReporterClusterAddon(managedCluster string) *unstructured.Unstructured {
	mca := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
	mca.SetGroupVersionKind(ManagedClusterAddOnGVK)
	mca.SetNamespace(managedCluster)
	mca.SetName(ReporterAddonName)
	return mca
}

// maxReportedLabels bounds how many of a backend record's labels a FleetCluster copies.
const maxReportedLabels = 32

// ReportedLabels returns a backend record's labels other than the backends' own (keys whose
// prefix ends in open-cluster-management.io or karmada.io), at most 32, by key.
func ReportedLabels(obj *unstructured.Unstructured) map[string]string {
	keys := make([]string, 0, len(obj.GetLabels()))
	for k := range obj.GetLabels() {
		prefix, _, hasPrefix := strings.Cut(k, "/")
		if hasPrefix && (strings.HasSuffix(prefix, "open-cluster-management.io") || strings.HasSuffix(prefix, "karmada.io")) {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) > maxReportedLabels {
		keys = keys[:maxReportedLabels]
	}
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = obj.GetLabels()[k]
	}
	return out
}

// KarmadaClusterZones is the zones a Karmada member registered with: spec.zones, or the older
// single spec.zone.
func KarmadaClusterZones(c *unstructured.Unstructured) []string {
	if zones, _, _ := unstructured.NestedStringSlice(c.Object, "spec", "zones"); len(zones) > 0 {
		return zones
	}
	if zone, _, _ := unstructured.NestedString(c.Object, "spec", "zone"); zone != "" {
		return []string{zone}
	}
	return nil
}
