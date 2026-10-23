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
	"fmt"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestBuildAgentPropagationPolicy(t *testing.T) {
	if _, err := BuildAgentPropagationPolicy("team", "planner", nil, nil); err == nil {
		t.Fatal("an empty cluster list selects every Karmada cluster; it must be refused")
	}
	pp, err := BuildAgentPropagationPolicy("team", "planner", []string{"us", "eu"}, map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}
	names, _, _ := unstructured.NestedStringSlice(pp.Object, "spec", "placement", "clusterAffinity", "clusterNames")
	if !slices.Equal(names, []string{"eu", "us"}) {
		t.Errorf("clusterNames = %v, want sorted [eu us]", names)
	}
	if deps, _, _ := unstructured.NestedBool(pp.Object, "spec", "propagateDeps"); !deps {
		t.Error("propagateDeps must be on: the agent's namespaced objects travel as its dependencies")
	}
	selectors, _, _ := unstructured.NestedSlice(pp.Object, "spec", "resourceSelectors")
	if len(selectors) != 1 || selectors[0].(map[string]any)["kind"] != "ManagedAgent" || selectors[0].(map[string]any)["name"] != "planner" {
		t.Errorf("resourceSelectors = %v", selectors)
	}
	if pp.GetNamespace() != "team" || pp.GetName() != "ma-planner" {
		t.Errorf("policy %s/%s", pp.GetNamespace(), pp.GetName())
	}
}

func TestSetTenantShare(t *testing.T) {
	policy := &unstructured.Unstructured{Object: map[string]any{}}
	clusterNames := func() []string {
		names, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "placement", "clusterAffinity", "clusterNames")
		return names
	}
	if !SetTenantShare(policy, "acme", "uid-a", []string{"eu"}) || !SetTenantShare(policy, "acme", "uid-b", []string{"us", "eu"}) {
		t.Fatal("shares remain")
	}
	if got := clusterNames(); !slices.Equal(got, []string{"eu", "us"}) {
		t.Errorf("union = %v, want [eu us]", got)
	}
	if policy.GetName() != "agentidp-tenant-acme" || policy.GetKind() != "ClusterPropagationPolicy" {
		t.Errorf("policy %s %s", policy.GetKind(), policy.GetName())
	}
	if !SetTenantShare(policy, "acme", "uid-b", nil) {
		t.Fatal("agent a still shares")
	}
	if got := clusterNames(); !slices.Equal(got, []string{"eu"}) {
		t.Errorf("after agent b leaves, union = %v, want [eu]: b's us goes, a's eu stays", got)
	}
	if SetTenantShare(policy, "acme", "uid-a", nil) {
		t.Error("with no shares left the policy must be deleted, not written with an empty list")
	}
}

func TestReadBindingStatusAndReported(t *testing.T) {
	binding := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"aggregatedStatus": []any{
		map[string]any{"clusterName": "eu", "applied": true, "status": map[string]any{"phase": "Ready"}},
		map[string]any{"clusterName": "us", "applied": false},
		map[string]any{"applied": true},
	}}}}
	got := ReadBindingStatus(binding)
	if len(got) != 2 || !got["eu"].Applied || got["eu"].Status["phase"] != "Ready" || got["us"].Applied {
		t.Errorf("members = %+v", got)
	}

	cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"region": "eu-west", "syncMode": "Push"}}}
	cluster.SetLabels(map[string]string{JurisdictionClaim: "EU", "other": "x"})
	if rep := KarmadaClusterReported(cluster); rep[RegionClaim] != "eu-west" || rep[JurisdictionClaim] != "EU" || len(rep) != 2 {
		t.Errorf("reported = %v", rep)
	}
	if KarmadaClusterSyncMode(cluster) != "Push" {
		t.Error("sync mode")
	}
	if ok, _ := KarmadaClusterReady(cluster); ok {
		t.Error("a cluster with no Ready condition is not ready")
	}
}

func TestReportedLabelsAndZones(t *testing.T) {
	c := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"zone": "eu-west-1a"}}}
	c.SetLabels(map[string]string{
		"tier": "gold", "cluster.open-cluster-management.io/clusterset": "fleet",
		"feature.open-cluster-management.io/addon-x": "available", "cluster.karmada.io/managed": "true",
	})
	if got := ReportedLabels(c); len(got) != 1 || got["tier"] != "gold" {
		t.Errorf("ReportedLabels = %v, want only tier (backends' own labels left out)", got)
	}
	if got := KarmadaClusterZones(c); len(got) != 1 || got[0] != "eu-west-1a" {
		t.Errorf("the older single zone is read: %v", got)
	}
	c.Object["spec"] = map[string]any{"zones": []any{"a", "b"}, "zone": "ignored"}
	if got := KarmadaClusterZones(c); len(got) != 2 {
		t.Errorf("spec.zones wins: %v", got)
	}
	many := map[string]string{}
	for i := range 40 {
		many[fmt.Sprintf("k%02d", i)] = "v"
	}
	c.SetLabels(many)
	if got := ReportedLabels(c); len(got) != maxReportedLabels {
		t.Errorf("capped at %d, got %d", maxReportedLabels, len(got))
	}
}
