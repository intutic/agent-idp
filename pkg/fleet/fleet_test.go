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

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestWorkName(t *testing.T) {
	if got := WorkName("team-a", "planner"); got != "ma-team-a-planner" {
		t.Errorf("WorkName = %q", got)
	}
	long := WorkName(strings.Repeat("n", 40), strings.Repeat("a", 40))
	if len(long) > 63 {
		t.Errorf("long WorkName is %d chars", len(long))
	}
	if long == WorkName(strings.Repeat("n", 40), strings.Repeat("a", 39)+"b") {
		t.Error("distinct long names must not collide")
	}
}

func TestBuildPlacement(t *testing.T) {
	p := BuildPlacement("team-a", "ma-planner", "agentidp-fleet", 1, []ClaimRequirement{
		{Name: "region.agentidp.io", Values: []string{"eu-west"}},
		{Name: JurisdictionClaim, Values: []string{"EU"}},
	})
	sets, _, _ := unstructured.NestedStringSlice(p.Object, "spec", "clusterSets")
	n, _, _ := unstructured.NestedInt64(p.Object, "spec", "numberOfClusters")
	if len(sets) != 1 || sets[0] != "agentidp-fleet" || n != 1 {
		t.Errorf("clusterSets=%v numberOfClusters=%d", sets, n)
	}
	preds, _, _ := unstructured.NestedSlice(p.Object, "spec", "predicates")
	exprs, _, _ := unstructured.NestedSlice(preds[0].(map[string]any), "requiredClusterSelector", "claimSelector", "matchExpressions")
	first := exprs[0].(map[string]any)
	if len(exprs) != 2 || first["key"] != JurisdictionClaim || first["operator"] != "In" {
		t.Errorf("matchExpressions = %v (want sorted, jurisdiction first)", exprs)
	}

	bare := BuildPlacement("ns", "p", "set", 2, nil)
	if _, found, _ := unstructured.NestedSlice(bare.Object, "spec", "predicates"); found {
		t.Error("no requirements must render no predicates")
	}

	// A tenant reservation (M23b): "every matching cluster" is numberOfClusters omitted, and a
	// DoesNotExist requirement renders with no values key — OCM rejects DoesNotExist with values.
	reserved := BuildPlacement("agentidp-system", TenantPlacementName("acme"), "tenant-acme", 0, []ClaimRequirement{
		UnreservedClusterRequirement(), TenantClaimRequirement("acme"),
	})
	if _, found, _ := unstructured.NestedInt64(reserved.Object, "spec", "numberOfClusters"); found {
		t.Error("numberOfClusters=0 must render no numberOfClusters (select every match)")
	}
	preds, _, _ = unstructured.NestedSlice(reserved.Object, "spec", "predicates")
	exprs, _, _ = unstructured.NestedSlice(preds[0].(map[string]any), "requiredClusterSelector", "claimSelector", "matchExpressions")
	if len(exprs) != 2 {
		t.Fatalf("matchExpressions = %v", exprs)
	}
	for _, raw := range exprs {
		e := raw.(map[string]any)
		if e["key"] != TenantClaim {
			t.Errorf("key = %v", e["key"])
		}
		switch e["operator"] {
		case OperatorIn:
			if values, _ := e["values"].([]any); len(values) != 1 || values[0] != "acme" {
				t.Errorf("In values = %v", e["values"])
			}
		case OperatorDoesNotExist:
			if _, has := e["values"]; has {
				t.Error("DoesNotExist must not carry values")
			}
		default:
			t.Errorf("operator = %v", e["operator"])
		}
	}
	if reserved.GetName() != "tenant-acme" {
		t.Errorf("TenantPlacementName = %q", reserved.GetName())
	}
}

func TestBuildClusterSetBinding(t *testing.T) {
	b := BuildClusterSetBinding("team-a", "agentidp-fleet")
	set, _, _ := unstructured.NestedString(b.Object, "spec", "clusterSet")
	if b.GetName() != "agentidp-fleet" || set != "agentidp-fleet" || b.GetNamespace() != "team-a" {
		t.Errorf("binding = %s/%s clusterSet=%s", b.GetNamespace(), b.GetName(), set)
	}
}

func TestDecidedClusters(t *testing.T) {
	decision := func(clusters ...string) unstructured.Unstructured {
		entries := make([]any, 0, len(clusters))
		for _, c := range clusters {
			entries = append(entries, map[string]any{"clusterName": c, "reason": ""})
		}
		return unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"decisions": entries}}}
	}
	got := DecidedClusters([]unstructured.Unstructured{decision("spoke-us", "spoke-eu"), decision("spoke-eu"), {Object: map[string]any{}}})
	if strings.Join(got, ",") != "spoke-eu,spoke-us" {
		t.Errorf("DecidedClusters = %v", got)
	}
}

func TestBuildManifestWorkAndReadStatus(t *testing.T) {
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "team-a"}}}
	tenant := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "platform.agentidp.io/v1beta1", "kind": "Tenant",
		"metadata": map[string]any{"name": "acme"},
	}}
	agent := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "platform.agentidp.io/v1beta1", "kind": "ManagedAgent",
		"metadata": map[string]any{"name": "planner", "namespace": "team-a"},
	}}
	ref := AgentRef{Namespace: "team-a", Name: "planner"}

	w := BuildManifestWork("spoke-eu", "ma-team-a-planner", map[string]string{"k": "v"}, ref, []*unstructured.Unstructured{ns, tenant, agent})
	if w.GetNamespace() != "spoke-eu" || w.GetLabels()["k"] != "v" {
		t.Errorf("work metadata = %s %v", w.GetNamespace(), w.GetLabels())
	}
	items, _, _ := unstructured.NestedSlice(w.Object, "spec", "workload", "manifests")
	if len(items) != 3 {
		t.Errorf("manifests = %d", len(items))
	}
	rules, _, _ := unstructured.NestedSlice(w.Object, "spec", "deleteOption", "selectivelyOrphans", "orphaningRules")
	if len(rules) != 2 {
		t.Errorf("orphaningRules = %v, want the Namespace and the Tenant", rules)
	}
	configs, _, _ := unstructured.NestedSlice(w.Object, "spec", "manifestConfigs")
	paths, _, _ := unstructured.NestedSlice(configs[0].(map[string]any)["feedbackRules"].([]any)[0].(map[string]any), "jsonPaths")
	if len(paths) != 3 {
		t.Errorf("feedback jsonPaths = %v", paths)
	}

	strVal := func(name, v string) any {
		return map[string]any{"name": name, "fieldValue": map[string]any{"type": "String", "string": v}}
	}
	_ = unstructured.SetNestedSlice(w.Object, []any{
		map[string]any{
			"resourceMeta": map[string]any{"kind": "Namespace", "name": "team-a"},
			"conditions":   []any{map[string]any{"type": "Applied", "status": "True"}},
		},
		map[string]any{
			"resourceMeta":   map[string]any{"kind": "ManagedAgent", "namespace": "team-a", "name": "planner"},
			"conditions":     []any{map[string]any{"type": "Applied", "status": "True"}},
			"statusFeedback": map[string]any{"values": []any{strVal(FeedbackPhase, "Ready"), strVal(FeedbackReady, "True"), strVal(FeedbackEndpoint, "http://x")}},
		},
	}, "status", "resourceStatus", "manifests")
	got := ReadWorkStatus(w, ref)
	if got != (WorkStatus{Applied: true, Phase: "Ready", Ready: "True", Endpoint: "http://x"}) {
		t.Errorf("ReadWorkStatus = %+v", got)
	}
	if ReadWorkStatus(w, AgentRef{Namespace: "team-a", Name: "other"}).Applied {
		t.Error("a different agent must not read as applied")
	}
}
