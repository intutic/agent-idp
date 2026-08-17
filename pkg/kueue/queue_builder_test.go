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

package kueue

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func testTenant(name string, maxGPUs int32) *platformv1alpha1.Tenant {
	return &platformv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: platformv1alpha1.TenantSpec{
			Quotas: platformv1alpha1.TenantQuotas{MaxGPUs: maxGPUs},
		},
	}
}

func TestQueueName(t *testing.T) {
	if got, want := QueueName("acme"), "tenant-acme"; got != want {
		t.Fatalf("QueueName(acme) = %q, want %q", got, want)
	}
}

func TestBuildClusterQueue_Identity(t *testing.T) {
	tenant := testTenant("acme", 2)
	cq := BuildClusterQueue(tenant, "default-flavor")

	if cq.GroupVersionKind() != ClusterQueueGVK {
		t.Fatalf("GVK = %v, want %v", cq.GroupVersionKind(), ClusterQueueGVK)
	}
	if cq.GetName() != "tenant-acme" {
		t.Fatalf("name = %q, want tenant-acme", cq.GetName())
	}
	if cq.GetNamespace() != "" {
		t.Fatalf("namespace = %q, want empty (ClusterQueue is cluster-scoped)", cq.GetNamespace())
	}
}

// clusterQueueResources digs spec.resourceGroups[0].flavors[0].resources out of cq —
// unstructured.NestedSlice can't index through a slice element by a numeric path segment,
// so this walks the []any chain by hand.
func clusterQueueResources(t *testing.T, cq *unstructured.Unstructured) []any {
	t.Helper()
	groups, found, err := unstructured.NestedSlice(cq.Object, "spec", "resourceGroups")
	if err != nil || !found || len(groups) == 0 {
		t.Fatalf("spec.resourceGroups: found=%v err=%v", found, err)
	}
	group, _ := groups[0].(map[string]any)
	flavors, _ := group["flavors"].([]any)
	if len(flavors) == 0 {
		t.Fatal("spec.resourceGroups[0].flavors is empty")
	}
	flavor, _ := flavors[0].(map[string]any)
	resources, _ := flavor["resources"].([]any)
	return resources
}

func TestBuildClusterQueue_GPUQuotaFromTenant(t *testing.T) {
	tenant := testTenant("acme", 4)
	cq := BuildClusterQueue(tenant, "default-flavor")

	var gotGPU string
	for _, r := range clusterQueueResources(t, cq) {
		entry, _ := r.(map[string]any)
		if entry["name"] == resourceGPU {
			gotGPU, _ = entry["nominalQuota"].(string)
		}
	}
	if gotGPU != "4" {
		t.Fatalf("nvidia.com/gpu nominalQuota = %q, want \"4\"", gotGPU)
	}
}

// TestBuildClusterQueue_ZeroGPUsDeniesNotSkips pins the M12e correction: MaxGPUs is a
// plain int32 (not *int32), so an unconfigured tenant gets a real ClusterQueue with
// nominalQuota: "0" — denying GPU fine-tune workloads until quota is explicitly granted —
// rather than this builder being skipped/omitted for that tenant.
func TestBuildClusterQueue_ZeroGPUsDeniesNotSkips(t *testing.T) {
	tenant := testTenant("no-gpu-tenant", 0)
	cq := BuildClusterQueue(tenant, "default-flavor")

	var gotGPU string
	var found bool
	for _, r := range clusterQueueResources(t, cq) {
		entry, _ := r.(map[string]any)
		if entry["name"] == resourceGPU {
			gotGPU, _ = entry["nominalQuota"].(string)
			found = true
		}
	}
	if !found {
		t.Fatal("no nvidia.com/gpu resource entry — a zero-GPU tenant must still get an explicit zero quota, not an omitted queue")
	}
	if gotGPU != "0" {
		t.Fatalf("nvidia.com/gpu nominalQuota = %q, want \"0\"", gotGPU)
	}
}

func TestBuildLocalQueue(t *testing.T) {
	tenant := testTenant("acme", 2)
	lq := BuildLocalQueue(tenant, "agentidp-pipelines")

	if lq.GroupVersionKind() != LocalQueueGVK {
		t.Fatalf("GVK = %v, want %v", lq.GroupVersionKind(), LocalQueueGVK)
	}
	if lq.GetName() != "tenant-acme" {
		t.Fatalf("name = %q, want tenant-acme", lq.GetName())
	}
	if lq.GetNamespace() != "agentidp-pipelines" {
		t.Fatalf("namespace = %q, want agentidp-pipelines", lq.GetNamespace())
	}
	clusterQueue, _, _ := unstructured.NestedString(lq.Object, "spec", "clusterQueue")
	if clusterQueue != "tenant-acme" {
		t.Fatalf("spec.clusterQueue = %q, want tenant-acme", clusterQueue)
	}
}
