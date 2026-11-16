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

package kai

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func resource(t *testing.T, q *unstructured.Unstructured, name string) map[string]any {
	t.Helper()
	r, ok, err := unstructured.NestedMap(q.Object, "spec", "resources", name)
	if err != nil || !ok {
		t.Fatalf("spec.resources.%s missing: %v", name, err)
	}
	return r
}

// A tenant's queue: CPU and memory unbounded (serving pods are non-preemptible, so they schedule
// only within quota: -1 is unlimited), GPUs held to maxGPUs, zero meaning none, as Kueue's.
func TestBuildTenantQueue(t *testing.T) {
	tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	tenant.Spec.Quotas.MaxGPUs = 2
	q := BuildTenantQueue(tenant, "agentidp")
	if q.GroupVersionKind() != QueueGVK || q.GetName() != "tenant-acme" || q.GetNamespace() != "" {
		t.Fatalf("queue %v %s/%s", q.GroupVersionKind(), q.GetNamespace(), q.GetName())
	}
	if p, _, _ := unstructured.NestedString(q.Object, "spec", "parentQueue"); p != "agentidp" {
		t.Errorf("parentQueue %q", p)
	}
	for _, r := range []string{"cpu", "memory"} {
		got := resource(t, q, r)
		if got["quota"] != int64(-1) || got["limit"] != int64(-1) {
			t.Errorf("%s = %v, want quota and limit -1", r, got)
		}
	}
	if gpu := resource(t, q, "gpu"); gpu["quota"] != int64(2) || gpu["limit"] != int64(2) {
		t.Errorf("gpu = %v, want quota and limit 2", gpu)
	}
	tenant.Spec.Quotas.MaxGPUs = 0
	if gpu := resource(t, BuildTenantQueue(tenant, "agentidp"), "gpu"); gpu["quota"] != int64(0) || gpu["limit"] != int64(0) {
		t.Errorf("no maxGPUs: gpu = %v, want none", gpu)
	}
}

// Schedule puts a pod template on KAI with its queue, and leaves the rest of the template alone.
func TestSchedule(t *testing.T) {
	tpl := &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x"}}}
	Schedule(tpl, "tenant-acme")
	if tpl.Spec.SchedulerName != SchedulerName || tpl.Labels[QueueLabel] != "tenant-acme" || tpl.Labels["app"] != "x" {
		t.Errorf("template %s %v", tpl.Spec.SchedulerName, tpl.Labels)
	}
	empty := &corev1.PodTemplateSpec{}
	Schedule(empty, "q")
	if empty.Labels[QueueLabel] != "q" {
		t.Errorf("labels %v", empty.Labels)
	}
}
