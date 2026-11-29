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

// Package kai puts serving pods on KAI Scheduler (kai-scheduler/KAI-Scheduler, v0.19): the
// scheduler name, the queue label every pod must carry, and the per-tenant Queue
// (scheduling.run.ai/v2), built as unstructured like pkg/kueue's objects.
//
// What KAI v0.19.0 does, checked on kind (2026-11-16):
//   - A pod with schedulerName kai-scheduler and no queue label lands in KAI's default-queue,
//     whose quota is 0: it never schedules. So every pod the platform puts on KAI is labelled.
//   - A Deployment's pods are non-preemptible (KAI's inference priority) and schedule only within
//     a queue's quota, never over it: a queue for them needs quota, not only a limit.
//   - KubeRay (batchScheduler.name=kai-scheduler) copies the RayCluster's queue label onto every
//     Ray pod, and KAI gang-schedules the cluster as one PodGroup (head plus minReplicas workers).
//   - A pod KAI cannot place says why in its PodScheduled condition ("OverLimit: ... quota has
//     reached the allowable limit of GPUs ...").
package kai

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

const (
	// SchedulerName is KAI's scheduler, as a pod's spec.schedulerName.
	SchedulerName = "kai-scheduler"
	// QueueLabel names a pod's (or a RayCluster's) KAI Queue.
	QueueLabel = "kai.scheduler/queue"
	// ServingSchedulerKAI is the operator's SERVING_SCHEDULER value that puts serving pods on KAI.
	ServingSchedulerKAI = "kai"
	// GPUSharingHamiCore is KAI's global.gpuSharingMode that caps each shared pod's GPU memory at
	// its share (HAMi-core in the container, installed with kai-resource-isolator): the pod sees
	// only its share, and an allocation past it fails. KAI's default, NonMemoryEnforced, caps
	// nothing, so each engine must hold itself to its share.
	GPUSharingHamiCore = "HamiCore"
)

// QueueGVK is KAI's Queue, cluster-scoped.
var QueueGVK = schema.GroupVersionKind{Group: "scheduling.run.ai", Version: "v2", Kind: "Queue"}

// QueueName is a tenant's KAI Queue: the same name its Kueue queues have.
func QueueName(tenant string) string { return "tenant-" + tenant }

// BuildTenantQueue is tenant's KAI Queue under parent: CPU and memory unbounded (quota -1, so
// non-preemptible serving pods schedule), GPUs held to quotas.maxGPUs as both quota and limit,
// zero meaning none, as the tenant's Kueue ClusterQueue grants.
func BuildTenantQueue(tenant *platformv1beta1.Tenant, parent string) *unstructured.Unstructured {
	share := func(n int64) map[string]any {
		return map[string]any{"quota": n, "limit": n, "overQuotaWeight": int64(1)}
	}
	q := &unstructured.Unstructured{}
	q.SetGroupVersionKind(QueueGVK)
	q.SetName(QueueName(tenant.Name))
	_ = unstructured.SetNestedField(q.Object, map[string]any{
		"parentQueue": parent,
		"resources": map[string]any{
			"cpu":    share(-1),
			"memory": share(-1),
			"gpu":    share(int64(tenant.Spec.Quotas.MaxGPUs)),
		},
	}, "spec")
	return q
}

// Schedule puts a pod template on KAI in queue.
func Schedule(tpl *corev1.PodTemplateSpec, queue string) {
	tpl.Spec.SchedulerName = SchedulerName
	if tpl.Labels == nil {
		tpl.Labels = map[string]string{}
	}
	tpl.Labels[QueueLabel] = queue
}
