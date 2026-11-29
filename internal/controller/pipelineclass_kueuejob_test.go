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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/job"
)

// M23j: a kueue-job PipelineClass runs each build as one Job that Kueue admits, and with
// multiKueue sends it through the tenant's MultiKueue queue to a fleet cluster that admits it.
var _ = Describe("PipelineClass kueue-job (M23j)", func() {
	ctx := context.Background()
	const check = "agentidp-fleet"

	newNS := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kj-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	newClass := func(ns string, multiKueue bool) *platformv1beta1.PipelineClass {
		class := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "kj-" + randSuffix()},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKueueJob,
				KueueJob: &platformv1beta1.PipelineClassKueueJob{Namespace: ns, MultiKueue: multiKueue,
					Pipelines: []platformv1beta1.KueueJobPipeline{{Name: "stub", Image: "rclone/rclone:1.75.2",
						Command: []string{"/bin/sh", "-c", "echo $PARAM_EXPORT_PREFIX"}}}}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		return class
	}
	ready := func(r *PipelineClassReconciler, class *platformv1beta1.PipelineClass) *metav1.Condition {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: class.Name}})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.PipelineClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, got)).To(Succeed())
		return apimeta.FindStatusCondition(got.Status.Conditions, "Ready")
	}
	setActive := func(name string, active bool) {
		ac := &unstructured.Unstructured{}
		ac.SetGroupVersionKind(pkgkueue.AdmissionCheckGVK)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, ac); err != nil {
			ac.SetName(name)
			Expect(unstructured.SetNestedMap(ac.Object, map[string]any{"controllerName": "kueue.x-k8s.io/multikueue",
				"parameters": map[string]any{"apiGroup": "kueue.x-k8s.io", "kind": "MultiKueueConfig", "name": name}}, "spec")).To(Succeed())
			Expect(k8sClient.Create(ctx, ac)).To(Succeed())
		}
		status := "False"
		if active {
			status = "True"
		}
		Expect(unstructured.SetNestedSlice(ac.Object, []any{map[string]any{"type": "Active", "status": status, "reason": "Test",
			"message": "workers " + status, "lastTransitionTime": "2026-11-17T00:00:00Z"}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, ac)).To(Succeed())
	}

	It("is Ready with Kueue served, and with multiKueue only once the operator's MultiKueue admission check is Active", func() {
		ns := newNS()
		r := &PipelineClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		local := newClass(ns, false)
		Expect(ready(r, local).Reason).To(Equal("KueueNotEnabled"))
		r.KueueEnabled, r.DefaultKueueQueue = true, "default"
		Expect(ready(r, local).Status).To(Equal(metav1.ConditionTrue))
		lq := &unstructured.Unstructured{}
		lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "default"}, lq)).To(Succeed(), "the fallback queue for builds with no tenant")

		fleet := newClass(newNS(), true)
		Expect(ready(r, fleet).Reason).To(Equal("MultiKueueNotConfigured"))
		r.MultiKueueCheck = check
		Expect(ready(r, fleet).Reason).To(Equal("MultiKueueNotConfigured"), "the admission check does not exist yet")
		setActive(check, false)
		c := ready(r, fleet)
		Expect(c.Reason).To(Equal("MultiKueueNotActive"))
		Expect(c.Message).To(ContainSubstring("workers False"))
		setActive(check, true)
		Expect(ready(r, fleet).Status).To(Equal(metav1.ConditionTrue))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fleet.Name}, fleet)).To(Succeed())
		fleet.Spec.KueueJob.MultiKueue = false
		Expect(k8sClient.Update(ctx, fleet)).To(MatchError(ContainSubstring("multiKueue is immutable")))
	})

	It("gives each tenant a MultiKueue queue pair, and its queues on every OCM worker the MultiKueue config names", func() {
		mkNS := newNS()
		newClass(mkNS, true)
		config := &unstructured.Unstructured{}
		config.SetGroupVersionKind(pkgkueue.MultiKueueConfigGVK)
		config.SetName(check)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: check}, config); err != nil {
			Expect(unstructured.SetNestedStringSlice(config.Object, []string{"spoke-a", "spoke-b", "not-ocm", "terminating-ocm"}, "spec", "clusters")).To(Succeed())
			Expect(k8sClient.Create(ctx, config)).To(Succeed())
		}
		setActive(check, true)
		for _, cluster := range []string{"spoke-a", "spoke-b", "terminating-ocm"} {
			_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster}})
			if cluster == "terminating-ocm" {
				continue // a namespace without its ManagedCluster (one left by a torn-down OCM) is no OCM worker
			}
			mc := &unstructured.Unstructured{}
			mc.SetGroupVersionKind(fleet.ManagedClusterGVK)
			mc.SetName(cluster)
			_ = k8sClient.Create(ctx, mc)
		}
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "mk-" + randSuffix()}}
		tenant.Spec.Quotas.MaxGPUs = 1
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			KueueEnabled: true, PipelinesNamespace: testDefaultNamespace, MultiKueueCheck: check}
		key := types.NamespacedName{Name: tenant.Name}
		_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		mkName := pkgkueue.MultiKueueQueueName(tenant.Name)
		cq := &unstructured.Unstructured{}
		cq.SetGroupVersionKind(pkgkueue.ClusterQueueGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: mkName}, cq)).To(Succeed())
		checks, _, _ := unstructured.NestedSlice(cq.Object, "spec", "admissionChecksStrategy", "admissionChecks")
		Expect(checks).To(ConsistOf(HaveKeyWithValue("name", check)))
		lq := &unstructured.Unstructured{}
		lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: mkNS, Name: mkName}, lq)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: mkNS, Name: pkgkueue.QueueName(tenant.Name)}, lq)).NotTo(Succeed(),
			"a multiKueue class's namespace holds only the MultiKueue queue")

		work := func(cluster string) error {
			w := &unstructured.Unstructured{}
			w.SetGroupVersionKind(pkgkueue.ManifestWorkGVK)
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: cluster, Name: mkName}, w)
		}
		Expect(work("spoke-a")).To(Succeed())
		Expect(work("spoke-b")).To(Succeed())
		Expect(work("terminating-ocm")).NotTo(Succeed(), "a namespace alone makes no OCM worker")

		By("a worker leaving the config loses its work")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: check}, config)).To(Succeed())
		Expect(unstructured.SetNestedStringSlice(config.Object, []string{"spoke-a"}, "spec", "clusters")).To(Succeed())
		Expect(k8sClient.Update(ctx, config)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(work("spoke-a")).To(Succeed())
		Expect(work("spoke-b")).NotTo(Succeed())
	})

	It("runs a build as a Job in its tenant's MultiKueue queue, and refuses what the class cannot run", func() {
		mkNS := newNS()
		class := newClass(mkNS, true)
		r := &PipelineClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper(), KueueEnabled: true, MultiKueueCheck: check}
		setActive(check, true)
		Expect(ready(r, class).Status).To(Equal(metav1.ConditionTrue))

		team := newNS()
		Expect(k8sClient.Create(ctx, &platformv1beta1.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: team},
			Spec: platformv1beta1.ModelArtifactSpec{Source: platformv1beta1.SourceRef{Type: "huggingface", Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
				Format: "safetensors"}})).To(Succeed())
		build := func(name, pipeline string, rl bool) *platformv1beta1.ModelBuild {
			mb := &platformv1beta1.ModelBuild{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: team},
				Spec: platformv1beta1.ModelBuildSpec{Method: "unsloth-qlora", Base: platformv1beta1.ModelBuildBase{ArtifactRef: "base"},
					Exports:     []platformv1beta1.ModelBuildExport{{Format: "lora", Target: "vllm-dynamic-lora"}},
					PipelineRef: pipeline, PipelineClassName: class.Name}}
			if rl {
				mb.Spec.Method = "openrl"
				mb.Spec.RL = &platformv1beta1.ModelBuildRL{Image: "openrl:test", Command: []string{"python", "loop.py"}}
			}
			Expect(k8sClient.Create(ctx, mb)).To(Succeed())
			return mb
		}
		mbr := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: newFakePipelineRunner(), KueueEnabled: true}
		run := func(mb *platformv1beta1.ModelBuild) *metav1.Condition {
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: mb.Namespace, Name: mb.Name}}
			_, _ = mbr.Reconcile(ctx, req)
			_, err := mbr.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
			return apimeta.FindStatusCondition(mb.Status.Conditions, platformv1beta1.ConditionTrainingComplete)
		}

		By("no tenant: a MultiKueue build has no queue to go to")
		lone := build("lone", "stub", false)
		Expect(run(lone).Reason).To(Equal(reasonUnsupportedPipeline))
		Expect(run(lone).Message).To(ContainSubstring("names no tenant"))

		Expect(k8sClient.Create(ctx, &platformv1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: team},
			Spec: platformv1beta1.WorkspaceSpec{TenantRef: "acme"}})).To(Succeed())
		ok := build("ok", "stub", false)
		Expect(run(ok)).To(BeNil())
		jobs := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, jobs, client.InNamespace(mkNS))).To(Succeed())
		Expect(jobs.Items).To(HaveLen(1))
		j := jobs.Items[0]
		Expect(j.Labels).To(HaveKeyWithValue(job.QueueLabel, "tenant-acme-mk"))
		Expect(*j.Spec.Suspend).To(BeTrue())
		Expect(j.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "PARAM_EXPORT_PREFIX", Value: exportPrefix(ok)}))
		Expect(ok.Status.Phase).To(Equal(platformv1beta1.PhaseProvisioning))

		Expect(run(build("other", "aidp-finetune-unsloth-real", false)).Message).To(ContainSubstring(`runs no pipeline "aidp-finetune-unsloth-real"`))
		Expect(run(build("rl", "stub", true)).Message).To(ContainSubstring(`pipeline "stub" of PipelineClass ` + class.Name + " has no rlServer"))

		By("an openrl pipeline runs only openrl builds, and an openrl build runs on it")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, class)).To(Succeed())
		class.Spec.KueueJob.Pipelines = append(class.Spec.KueueJob.Pipelines, platformv1beta1.KueueJobPipeline{Name: "aidp-rl-openrl",
			Image: "model-onboard:dev", RLServer: &platformv1beta1.KueueJobRLServer{Image: "openrl-server:dev"}})
		Expect(k8sClient.Update(ctx, class)).To(Succeed())
		Expect(run(build("plain-on-rl", "aidp-rl-openrl", false)).Message).To(ContainSubstring("only an openrl build (spec.rl) runs on it"))
		Expect(run(build("rl-ok", "aidp-rl-openrl", true))).To(BeNil())
		Expect(k8sClient.List(ctx, jobs, client.InNamespace(mkNS))).To(Succeed())
		Expect(jobs.Items).To(HaveLen(2))

		By("deleting a build cancels its Job even while the class is not Ready: it is a Job here, not an engine's run")
		setActive(check, false)
		Expect(ready(r, class).Status).To(Equal(metav1.ConditionFalse))
		Expect(k8sClient.Delete(ctx, ok)).To(Succeed())
		_, err := mbr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: team, Name: "ok"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: mkNS, Name: j.Name}, &batchv1.Job{})).To(
			WithTransform(apierrors.IsNotFound, BeTrue()), "the Job goes with its build")
	})

	It("leaves a fallback queue that exists alone, and makes its own without an owner", func() {
		ns := newNS()
		helm := &unstructured.Unstructured{}
		helm.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		helm.SetName("default")
		helm.SetNamespace(ns)
		helm.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "Helm"})
		Expect(unstructured.SetNestedField(helm.Object, "default", "spec", "clusterQueue")).To(Succeed())
		Expect(k8sClient.Create(ctx, helm)).To(Succeed())
		r := &PipelineClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			KueueEnabled: true, DefaultKueueQueue: "default"}
		Expect(ready(r, newClass(ns, false)).Status).To(Equal(metav1.ConditionTrue))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "default"}, helm)).To(Succeed())
		Expect(helm.GetOwnerReferences()).To(BeEmpty(), "Helm's queue gets no class owner, so deleting the class keeps it")
		Expect(helm.GetLabels()).NotTo(HaveKey(platformv1beta1.LabelManaged))

		fresh := newNS()
		Expect(ready(r, newClass(fresh, false)).Status).To(Equal(metav1.ConditionTrue))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: fresh, Name: "default"}, helm)).To(Succeed())
		Expect(helm.GetOwnerReferences()).To(BeEmpty(), "shared by every class in the namespace")
	})
})
