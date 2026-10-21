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

func TestManagedClusterAvailableAndClaims(t *testing.T) {
	mc := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"hubAcceptsClient": true},
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "HubAcceptedManagedCluster", "status": "True"},
				map[string]any{"type": "ManagedClusterJoined", "status": "True"},
				map[string]any{"type": "ManagedClusterConditionAvailable", "status": "Unknown"},
			},
			"clusterClaims": []any{
				map[string]any{"name": JurisdictionClaim, "value": "EU"},
				map[string]any{"name": "", "value": "dropped"},
			},
		},
	}}
	if ok, msg := ManagedClusterAvailable(mc); ok || !strings.Contains(msg, "ManagedClusterConditionAvailable") {
		t.Errorf("unavailable cluster: got %v %q", ok, msg)
	}
	conds, _, _ := unstructured.NestedSlice(mc.Object, "status", "conditions")
	conds[2].(map[string]any)["status"] = "True"
	_ = unstructured.SetNestedSlice(mc.Object, conds, "status", "conditions")
	if ok, _ := ManagedClusterAvailable(mc); !ok {
		t.Error("an accepted, joined, available cluster is available")
	}
	_ = unstructured.SetNestedField(mc.Object, false, "spec", "hubAcceptsClient")
	if ok, msg := ManagedClusterAvailable(mc); ok || !strings.Contains(msg, "hubAcceptsClient") {
		t.Errorf("a cluster the hub has not accepted: got %v %q", ok, msg)
	}
	if got := ManagedClusterClaims(mc); len(got) != 1 || got[JurisdictionClaim] != "EU" {
		t.Errorf("claims = %v", got)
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
