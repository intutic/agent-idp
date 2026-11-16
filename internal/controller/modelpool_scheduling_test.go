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
	"maps"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/ray"
)

// M66: serving pods on KAI Scheduler. A pool's pods go to its tenant's KAI Queue (else the
// default one), Standalone pods by scheduler name and label, Ray pools by the RayService's label,
// which KubeRay copies; a pool whose pods the scheduler cannot place says why.
var _ = Describe("ModelPool scheduling (M66)", func() {
	newNamespace := func(tenant string) string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pool-sched-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		if tenant != "" {
			Expect(k8sClient.Create(ctx, &platformv1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: ns.Name},
				Spec:       platformv1beta1.WorkspaceSpec{TenantRef: tenant},
			})).To(Succeed())
		}
		return ns.Name
	}
	newPool := func(ns, mode string) *platformv1beta1.ModelPool {
		artifact := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: ns},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
				Format: testArtifactFormat,
			},
		}
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		for _, c := range []string{platformv1beta1.ConditionVerified, platformv1beta1.ConditionLicenseApproved} {
			apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue, Reason: "Ok"})
		}
		Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: ns},
			Spec: platformv1beta1.ModelPoolSpec{
				BaseModel: "qwen-0.5b", ArtifactRef: "base",
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: mode},
			},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		return pool
	}
	ensureQueue := func(name string) {
		q := &unstructured.Unstructured{}
		q.SetGroupVersionKind(kai.QueueGVK)
		q.SetName(name)
		Expect(unstructured.SetNestedField(q.Object, map[string]any{}, "spec", "resources")).To(Succeed())
		if err := k8sClient.Create(ctx, q); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), err.Error())
		}
	}
	reconciler := func(scheduler string) *ModelPoolReconciler {
		return &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			ServingScheduler: scheduler, KAIDefaultQueue: "agentidp-serving", VolcanoQueue: "agentidp-serving-volcano"}
	}
	reconcileTwice := func(r *ModelPoolReconciler, pool *platformv1beta1.ModelPool) {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pool.Namespace, Name: pool.Name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
	}
	serving := func(pool *platformv1beta1.ModelPool) *metav1.Condition {
		got := &platformv1beta1.ModelPool{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: pool.Name}, got)).To(Succeed())
		return apimeta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionServing)
	}

	It("puts a Standalone pool's pods on KAI in its tenant's queue, and says why when KAI cannot place them", func() {
		ensureQueue("tenant-acme")
		ns := newNamespace("acme")
		pool := newPool(ns, "Standalone")
		r := reconciler(kai.ServingSchedulerKAI)
		reconcileTwice(r, pool)

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pool-standalone"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.SchedulerName).To(Equal(kai.SchedulerName))
		Expect(dep.Spec.Template.Labels).To(HaveKeyWithValue(kai.QueueLabel, "tenant-acme"))
		Expect(dep.Spec.Selector.MatchLabels).NotTo(HaveKey(kai.QueueLabel), "the selector is untouched")
		Expect(serving(pool).Reason).To(Equal("DeploymentNotReady"))

		By("a pod KAI cannot place: the pool's Serving condition carries KAI's reason")
		labels := maps.Clone(dep.Spec.Template.Labels)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pool-standalone-x", Namespace: ns, Labels: labels},
			Spec: corev1.PodSpec{SchedulerName: kai.SchedulerName, Containers: []corev1.Container{{Name: "c", Image: "x"}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		why := "OverLimit: tenant-acme quota has reached the allowable limit of GPUs. Limit is 0 GPUs, currently 0 GPUs allocated and workload requested 1 GPUs."
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable, Message: why}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		reconcileTwice(r, pool)
		cond := serving(pool)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonUnschedulable))
		Expect(cond.Message).To(Equal(why))
	})

	It("labels a Ray pool's RayService with the default KAI queue outside a tenant, and leaves Volcano's off", func() {
		ensureQueue("agentidp-serving")
		ns := newNamespace("")
		pool := newPool(ns, "RayService")
		reconcileTwice(reconciler(kai.ServingSchedulerKAI), pool)
		rs := &unstructured.Unstructured{}
		rs.SetGroupVersionKind(ray.RayServiceGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pool"}, rs)).To(Succeed())
		Expect(rs.GetLabels()).To(HaveKeyWithValue(kai.QueueLabel, "agentidp-serving"))
		Expect(rs.GetLabels()).NotTo(HaveKey("volcano.sh/queue-name"))

		By("its unplaceable Ray pods say why too, found through the RayService's cluster")
		Expect(unstructured.SetNestedField(rs.Object, "pool-abcde", "status", "activeServiceStatus", "rayClusterName")).To(Succeed())
		Expect(unstructured.SetNestedSlice(rs.Object, []any{map[string]any{"type": "Ready", "status": "False", "reason": "Initializing",
			"message": "waiting", "lastTransitionTime": "2026-11-16T00:00:00Z"}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, rs)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pool-abcde-head", Namespace: ns, Labels: map[string]string{"ray.io/cluster": "pool-abcde"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "x"}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable, Message: "NonPreemptibleOverQuota: ..."}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		reconcileTwice(reconciler(kai.ServingSchedulerKAI), pool)
		Expect(serving(pool).Reason).To(Equal(reasonUnschedulable))
		Expect(serving(pool).Message).To(Equal("NonPreemptibleOverQuota: ..."))
	})

	It("holds a pool whose KAI queue is missing or ambiguous, rather than use a queue its tenant's limits do not hold, and moves it when bound", func() {
		By("a tenant that has made no queue")
		ns := newNamespace("ghost-" + randSuffix())
		pool := newPool(ns, "Standalone")
		r := reconciler(kai.ServingSchedulerKAI)
		reconcileTwice(r, pool)
		Expect(serving(pool).Reason).To(Equal(reasonKAIQueueNotReady))
		Expect(serving(pool).Message).To(ContainSubstring("does not exist"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pool-standalone"}, &appsv1.Deployment{})).NotTo(Succeed(),
			"no pods until the queue exists")

		By("the tenant's queue appears")
		ws := &platformv1beta1.Workspace{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "ws"}, ws)).To(Succeed())
		ensureQueue(kai.QueueName(ws.Spec.TenantRef))
		Expect(r.poolsInWorkspaceNamespace(ctx, ws)).To(ConsistOf(HaveField("NamespacedName", types.NamespacedName{Namespace: ns, Name: "pool"})))
		reconcileTwice(r, pool)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pool-standalone"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Labels).To(HaveKeyWithValue(kai.QueueLabel, kai.QueueName(ws.Spec.TenantRef)))

		By("a second Workspace naming another tenant")
		Expect(k8sClient.Create(ctx, &platformv1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws2", Namespace: ns},
			Spec: platformv1beta1.WorkspaceSpec{TenantRef: "other"}})).To(Succeed())
		reconcileTwice(r, pool)
		Expect(serving(pool).Reason).To(Equal(reasonKAIQueueNotReady))
		Expect(serving(pool).Message).To(ContainSubstring("name tenants"))
	})

	It("leaves pools as they were when serving pods are not on KAI", func() {
		ns := newNamespace("acme")
		pool := newPool(ns, "Standalone")
		reconcileTwice(reconciler(""), pool)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pool-standalone"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.SchedulerName).NotTo(Equal(kai.SchedulerName))
		Expect(dep.Spec.Template.Labels).NotTo(HaveKey(kai.QueueLabel))

		ray2 := newPool(newNamespace(""), "RayService")
		reconcileTwice(reconciler(""), ray2)
		rs := &unstructured.Unstructured{}
		rs.SetGroupVersionKind(ray.RayServiceGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ray2.Namespace, Name: "pool"}, rs)).To(Succeed())
		Expect(rs.GetLabels()).To(HaveKeyWithValue("volcano.sh/queue-name", "agentidp-serving-volcano"))
	})

	It("gives each tenant a KAI Queue under the parent, its GPUs held to maxGPUs", func() {
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "kai-" + randSuffix()}}
		tenant.Spec.Quotas.MaxGPUs = 3
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			KAIParentQueue: "agentidp"}
		key := types.NamespacedName{Name: tenant.Name}
		_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		q := &unstructured.Unstructured{}
		q.SetGroupVersionKind(kai.QueueGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: kai.QueueName(tenant.Name)}, q)).To(Succeed())
		parent, _, _ := unstructured.NestedString(q.Object, "spec", "parentQueue")
		Expect(parent).To(Equal("agentidp"))
		limit, _, _ := unstructured.NestedFieldNoCopy(q.Object, "spec", "resources", "gpu", "limit")
		Expect(limit).To(BeNumerically("==", 3))
		Expect(q.GetOwnerReferences()).To(ContainElement(HaveField("Name", tenant.Name)), "garbage-collected with its tenant")

		got := &platformv1beta1.Tenant{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, conditionKAIQueueReady)).To(BeTrue())

		By("serving pods leave KAI: the condition goes")
		off := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		_, err = off.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(apimeta.FindStatusCondition(got.Status.Conditions, conditionKAIQueueReady)).To(BeNil())
	})
})
