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

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/kai"
)

// reasonUnschedulable is a pool's Serving reason while the scheduler cannot place its pods; the
// message is the scheduler's own (KAI's names the queue and the limit).
const reasonUnschedulable = "Unschedulable"

// onKAI reports whether serving pods go to KAI Scheduler (SERVING_SCHEDULER=kai).
func (r *ModelPoolReconciler) onKAI() bool { return r.ServingScheduler == kai.ServingSchedulerKAI }

// reasonKAIQueueNotReady is a pool's Serving reason while its KAI queue cannot be named or does
// not exist: the pool waits rather than fall back to a queue its tenant's limits do not hold.
const reasonKAIQueueNotReady = "KAIQueueNotReady"

// kaiQueue is the KAI Queue a pool's pods schedule in: its tenant's (the Workspaces in its
// namespace name the tenant, as for a ModelBuild's Kueue queue), else KAIDefaultQueue for a
// namespace no tenant claims. Empty when serving pods are not on KAI. problem, when set, is why the
// pool cannot be scheduled yet: Workspaces naming two tenants, or a queue that does not exist (the
// Tenant has not made it), so its pods never land in a queue their tenant's GPU limit does not hold.
func (r *ModelPoolReconciler) kaiQueue(ctx context.Context, pool *platformv1beta1.ModelPool) (queue, problem string, err error) {
	if !r.onKAI() {
		return "", "", nil
	}
	var workspaces platformv1beta1.WorkspaceList
	if err := r.List(ctx, &workspaces, client.InNamespace(pool.Namespace)); err != nil {
		return "", "", err
	}
	tenants := map[string]bool{}
	for _, w := range workspaces.Items {
		if w.Spec.TenantRef != "" {
			tenants[w.Spec.TenantRef] = true
		}
	}
	switch names := slices.Sorted(maps.Keys(tenants)); len(names) {
	case 0:
		queue = r.KAIDefaultQueue
	case 1:
		queue = kai.QueueName(names[0])
	default:
		return "", fmt.Sprintf("namespace %s's Workspaces name tenants %s: a pool schedules in one tenant's KAI queue", pool.Namespace,
			strings.Join(names, ", ")), nil
	}
	// Unstructured, so the read is not served from (and does not start) a cache of KAI's Queues.
	q := &unstructured.Unstructured{}
	q.SetGroupVersionKind(kai.QueueGVK)
	switch err := r.Get(ctx, client.ObjectKey{Name: queue}, q); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return "", fmt.Sprintf("KAI Queue %s does not exist (a Tenant makes its own queue; the chart makes %s)", queue, r.KAIDefaultQueue), nil
	case err != nil:
		return "", "", err
	}
	return queue, "", nil
}

// poolsInWorkspaceNamespace maps a Workspace to the pools in its namespace, whose KAI queue it names.
func (r *ModelPoolReconciler) poolsInWorkspaceNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	if !r.onKAI() {
		return nil
	}
	pools := &platformv1beta1.ModelPoolList{}
	if err := r.List(ctx, pools, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(pools.Items))
	for _, p := range pools.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&p)})
	}
	return out
}

// waitForKAIQueue reports a pool's KAI queue problem on its Serving condition and looks again later.
func (r *ModelPoolReconciler) waitForKAIQueue(ctx context.Context, pool *platformv1beta1.ModelPool, problem string) (ctrl.Result, error) {
	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing, metav1.ConditionFalse, reasonKAIQueueNotReady, problem)
	return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, r.Status().Update(ctx, pool)
}

// unschedulable is why the scheduler cannot place a pod matching selector in namespace (the
// first such pod's PodScheduled message), or "" when every pod is placed or none exists.
func (r *ModelPoolReconciler) unschedulable(ctx context.Context, namespace string, selector map[string]string) (string, error) {
	if len(selector) == 0 {
		return "", nil
	}
	// Unstructured, so the list is not served from (and does not start) a cluster-wide Pod cache.
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels(selector)); err != nil {
		return "", err
	}
	for _, item := range list.Items {
		var p corev1.Pod
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &p); err != nil {
			return "", err
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
				if c.Message == "" {
					return "pod " + p.Name + " cannot be scheduled", nil
				}
				return c.Message, nil
			}
		}
	}
	return "", nil
}

// rayUnschedulable is unschedulable for the Ray clusters a RayService runs (its active and its
// pending one, from its status).
func (r *ModelPoolReconciler) rayUnschedulable(ctx context.Context, rs *unstructured.Unstructured) (string, error) {
	for _, status := range []string{"activeServiceStatus", "pendingServiceStatus"} {
		name, _, _ := unstructured.NestedString(rs.Object, "status", status, "rayClusterName")
		if name == "" {
			continue
		}
		if msg, err := r.unschedulable(ctx, rs.GetNamespace(), map[string]string{"ray.io/cluster": name}); err != nil || msg != "" {
			return msg, err
		}
	}
	return "", nil
}

// servingDeployments reads a Standalone pool's Deployments: the engine's (live) and a disaggregated
// pool's prefill replicas, without which its requests fail. reason is "" once each has a ready
// replica; otherwise it and msg say which does not, and why when its pods cannot be scheduled.
func (r *ModelPoolReconciler) servingDeployments(ctx context.Context, pool *platformv1beta1.ModelPool, engine string) (
	live *appsv1.Deployment, reason, msg string, err error) {
	names := []string{engine}
	if vllmstandalone.Disaggregated(pool) && poolEngine(pool) == platformv1beta1.ServingEngineVLLM {
		names = append(names, vllmstandalone.PrefillDeploymentName(pool))
	}
	for i, name := range names {
		d := &appsv1.Deployment{}
		getErr := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: name}, d)
		if getErr != nil && !apierrors.IsNotFound(getErr) {
			return nil, "", "", getErr
		}
		if i == 0 {
			live = d
		}
		if getErr == nil && d.Status.ReadyReplicas > 0 {
			continue
		}
		reason = "DeploymentNotReady"
		if i > 0 {
			msg = "prefill Deployment " + name + " has no ready replica"
		}
		if getErr == nil && d.Spec.Selector != nil {
			why, err := r.unschedulable(ctx, d.Namespace, d.Spec.Selector.MatchLabels)
			if err != nil {
				return nil, "", "", err
			}
			if why != "" {
				reason, msg = reasonUnschedulable, why
			}
		}
		return live, reason, msg, nil
	}
	return live, "", "", nil
}
