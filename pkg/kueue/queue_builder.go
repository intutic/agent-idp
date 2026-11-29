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
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// queueNamePrefix names every per-tenant ClusterQueue/LocalQueue pair deterministically
// from the owning Tenant, so TenantReconciler never has to store the name anywhere —
// QueueName(tenant.Name) is always recomputable.
const queueNamePrefix = "tenant-"

// QueueName derives the deterministic ClusterQueue/LocalQueue name for tenant. Both
// objects share one name — a ClusterQueue and its per-namespace LocalQueue don't collide
// on name since they're different kinds, and giving both the tenant's own name keeps
// `kubectl get clusterqueue/localqueue tenant-<x>` predictable without a lookup.
func QueueName(tenantName string) string {
	return queueNamePrefix + tenantName
}

// MultiKueueQueueName is a tenant's MultiKueue ClusterQueue and LocalQueue (M23j): its builds on a
// multiKueue kueue-job class, which the queue's admission check sends to the fleet.
func MultiKueueQueueName(tenantName string) string { return QueueName(tenantName) + "-mk" }

// generousCPUQuota/generousMemoryQuota are deliberately large sentinel nominalQuota
// values for resources Tenant doesn't carry its own quota field for (only maxGPUs maps to
// a real per-tenant limit today — see TenantQuotas' doc). GPU is the enforced constraint;
// CPU/memory quota over the fine-tune pipeline is left to whatever the underlying node
// pool can physically schedule, not Kueue admission.
const (
	generousCPUQuota    = "1000"
	generousMemoryQuota = "4Ti"
)

// resourceCPU/resourceMemory/resourceGPU name the three resources every per-tenant
// ClusterQueue covers — matching charts/agent-idp/templates/kueue/default-queues.yaml's
// tenant-less fallback queue shape exactly, so `kubectl describe clusterqueue` reads the
// same regardless of which queue a Workload landed in.
const (
	resourceCPU    = "cpu"
	resourceMemory = "memory"
	resourceGPU    = "nvidia.com/gpu"
)

// BuildClusterQueue renders a cluster-scoped ClusterQueue for tenant, granting
// tenant.Spec.Quotas.MaxGPUs GPUs (a real, possibly-zero int32, not a pointer — an
// unconfigured tenant gets nominalQuota: 0, correctly denying GPU fine-tune workloads
// until quota is explicitly granted, rather than silently falling back to some other
// queue) under flavorName. Caller (TenantReconciler) is responsible for the Tenant
// ownerRef via Applier.Apply — this function only builds the object.
func BuildClusterQueue(tenant *platformv1beta1.Tenant, flavorName string) *unstructured.Unstructured {
	gpuQuota := fmt.Sprintf("%d", tenant.Spec.Quotas.MaxGPUs)

	spec := map[string]any{
		"namespaceSelector": map[string]any{},
		"resourceGroups": []any{
			map[string]any{
				"coveredResources": []any{resourceCPU, resourceMemory, resourceGPU},
				"flavors": []any{
					map[string]any{
						"name": flavorName,
						"resources": []any{
							map[string]any{"name": resourceCPU, "nominalQuota": generousCPUQuota},
							map[string]any{"name": resourceMemory, "nominalQuota": generousMemoryQuota},
							map[string]any{"name": resourceGPU, "nominalQuota": gpuQuota},
						},
					},
				},
			},
		},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ClusterQueueGVK)
	u.SetName(QueueName(tenant.Name))
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

// BuildLocalQueue renders the namespaced LocalQueue that lets Workloads submitted into
// namespace actually admit against tenant's ClusterQueue — Kueue requires a LocalQueue
// live in the same namespace as the Workload it admits, so this targets the shared
// pipelines namespace (every fine-tune Workflow this operator submits runs there
// regardless of which tenant's ModelBuild triggered it — see
// pkg/pipelinerunner/argo.DefaultNamespace) or a Kubeflow Pipelines namespace, never a
// tenant's own namespace.
func BuildLocalQueue(tenant *platformv1beta1.Tenant, namespace string) *unstructured.Unstructured {
	name := QueueName(tenant.Name)
	spec := map[string]any{"clusterQueue": name}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(LocalQueueGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

// BuildMultiKueueClusterQueue is a tenant's MultiKueue ClusterQueue (M23j): the tenant's quota, as
// BuildClusterQueue grants it, with the admission check (controller kueue.x-k8s.io/multikueue)
// that sends each build admitted here to a fleet cluster that admits it too.
func BuildMultiKueueClusterQueue(tenant *platformv1beta1.Tenant, flavorName, admissionCheck string) *unstructured.Unstructured {
	cq := BuildClusterQueue(tenant, flavorName)
	cq.SetName(MultiKueueQueueName(tenant.Name))
	// v1beta2 has no spec.admissionChecks: a check that runs for every flavor is a strategy rule
	// without onFlavors.
	_ = unstructured.SetNestedSlice(cq.Object, []any{map[string]any{"name": admissionCheck}},
		"spec", "admissionChecksStrategy", "admissionChecks")
	return cq
}

// BuildNamedLocalQueue is LocalQueue name in namespace, pointing at clusterQueue.
func BuildNamedLocalQueue(name, namespace, clusterQueue string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(LocalQueueGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedField(u.Object, clusterQueue, "spec", "clusterQueue")
	return u
}

// BuildWorkerQueuesWork is the OCM ManifestWork that readies MultiKueue worker cluster for a
// tenant's builds: Kueue runs a dispatched build in the namespace and LocalQueue of the same names
// as on the manager, so the work carries each namespace and the tenant's MultiKueue LocalQueue in
// it, pointing at the worker's own build queue (workerQueue), whose quota is the worker's. The
// namespaces are shared by every tenant's work and are orphaned when one is deleted.
func BuildWorkerQueuesWork(cluster, tenant string, namespaces []string, workerQueue string) *unstructured.Unstructured {
	name := MultiKueueQueueName(tenant)
	manifests, orphans := make([]any, 0, 2*len(namespaces)), make([]any, 0, len(namespaces))
	for _, ns := range namespaces {
		manifests = append(manifests, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns}})
		orphans = append(orphans, map[string]any{"group": "", "resource": "namespaces", "name": ns})
	}
	for _, ns := range namespaces {
		manifests = append(manifests, BuildNamedLocalQueue(name, ns, workerQueue).Object)
	}
	w := &unstructured.Unstructured{}
	w.SetGroupVersionKind(ManifestWorkGVK)
	w.SetName(name)
	w.SetNamespace(cluster)
	_ = unstructured.SetNestedField(w.Object, map[string]any{
		"workload": map[string]any{"manifests": manifests},
		"deleteOption": map[string]any{
			"propagationPolicy":  "SelectivelyOrphan",
			"selectivelyOrphans": map[string]any{"orphaningRules": orphans},
		},
	}, "spec")
	return w
}

// BuildWorkerQueuesPolicy is the Karmada PropagationPolicy that readies Karmada member clusters
// for a tenant's MultiKueue builds, as BuildWorkerQueuesWork does an OCM cluster: it sends the
// tenant's MultiKueue LocalQueue template in namespace (on the Karmada control plane, beside the
// namespace, which Karmada syncs to every member itself) to exactly clusters. Never call it with no
// clusters: an empty clusterNames selects every member.
func BuildWorkerQueuesPolicy(tenant, namespace string, clusters []string) *unstructured.Unstructured {
	name := MultiKueueQueueName(tenant)
	names := make([]any, 0, len(clusters))
	for _, c := range clusters {
		names = append(names, c)
	}
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(KarmadaPropagationPolicyGVK)
	p.SetName(name)
	p.SetNamespace(namespace)
	_ = unstructured.SetNestedField(p.Object, map[string]any{
		"resourceSelectors": []any{map[string]any{"apiVersion": LocalQueueGVK.GroupVersion().String(), "kind": LocalQueueGVK.Kind, "name": name}},
		"placement":         map[string]any{"clusterAffinity": map[string]any{"clusterNames": names}},
	}, "spec")
	return p
}
