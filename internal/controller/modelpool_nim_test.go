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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/nim"
)

// M67: a pool on a nim ServingClass runs its artifact's NIM image as a NIMService, pinned to the
// digest onboarding verified, and serves once the NIM is Ready under the pool's baseModel.
var _ = Describe("ModelPool on a nim ServingClass (M67)", func() {
	const digest = "sha256:0123456789abcdef"
	var reconcileWith func(*ModelPoolReconciler, *platformv1beta1.ModelPool) *metav1.Condition
	newNS := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "nim-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	nimClass := func() *platformv1beta1.ServingClass {
		class := &platformv1beta1.ServingClass{ObjectMeta: metav1.ObjectMeta{Name: "nim-" + randSuffix()},
			Spec: platformv1beta1.ServingClassSpec{Provider: platformv1beta1.ServingProviderNIM,
				NIM: &platformv1beta1.ServingClassNIM{AuthSecretName: "ngc-api", ImagePullSecretName: "ngc-pull"}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		r := &ServingClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: class.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, class)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(class.Status.Conditions, "Ready")).To(BeTrue(), "envtest serves the NIMService CRD")
		return class
	}
	artifact := func(ns, ref, uri string) {
		a := &platformv1beta1.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: ns},
			Spec: platformv1beta1.ModelArtifactSpec{Source: platformv1beta1.SourceRef{Type: "oci", Ref: ref}, Format: "image"}}
		Expect(k8sClient.Create(ctx, a)).To(Succeed())
		for _, c := range []string{platformv1beta1.ConditionVerified, platformv1beta1.ConditionLicenseApproved} {
			apimeta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue, Reason: "Ok"})
		}
		a.Status.URI = uri
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
	}
	pool := func(ns, class string, mut func(*platformv1beta1.ModelPoolSpec)) *platformv1beta1.ModelPool {
		p := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "llama", Namespace: ns},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "meta/llama-3.2-1b-instruct", ArtifactRef: "base",
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", ClassName: class},
				Hardware:    &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}}}
		if mut != nil {
			mut(&p.Spec)
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}
	reconcileTwice := func(p *platformv1beta1.ModelPool) *metav1.Condition {
		return reconcileWith(&ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}, p)
	}
	It("serves a NIM on a KAI share only where KAI caps the share's GPU memory (HamiCore)", func() {
		class := nimClass()
		ns := newNS()
		artifact(ns, "nvcr.io/nim/meta/llama-3.1-8b-instruct:1.15.5", "oci://nvcr.io/nim/meta/llama-3.1-8b-instruct@"+digest)
		p := pool(ns, class.Name, func(s *platformv1beta1.ModelPoolSpec) {
			s.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1, Fractional: "kai", GPUFraction: "0.75"}
		})
		queue := &unstructured.Unstructured{}
		queue.SetGroupVersionKind(kai.QueueGVK)
		queue.SetName("nim-share-" + randSuffix())
		Expect(unstructured.SetNestedField(queue.Object, map[string]any{}, "spec", "resources")).To(Succeed())
		Expect(k8sClient.Create(ctx, queue)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, queue) })
		onKAI := func(mode string) *ModelPoolReconciler {
			return &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
				ServingScheduler: kai.ServingSchedulerKAI, KAIDefaultQueue: queue.GetName(), KAIGPUSharingMode: mode}
		}
		cond := reconcileWith(onKAI(""), p)
		Expect(cond.Reason).To(Equal(reasonNIMUnsupported))
		Expect(cond.Message).To(ContainSubstring("HamiCore"))

		Expect(reconcileWith(onKAI(kai.GPUSharingHamiCore), p).Reason).To(Equal("NIMServiceNotReady"))
		svc := &unstructured.Unstructured{}
		svc.SetGroupVersionKind(nim.NIMServiceGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "llama"}, svc)).To(Succeed())
		fraction, _, _ := unstructured.NestedString(svc.Object, "spec", "annotations", "gpu-fraction")
		scheduler, _, _ := unstructured.NestedString(svc.Object, "spec", "schedulerName")
		Expect(fraction).To(Equal("0.75"))
		Expect(scheduler).To(Equal(kai.SchedulerName))
	})
	reconcileWith = func(r *ModelPoolReconciler, p *platformv1beta1.ModelPool) *metav1.Condition {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name}}
		_, _ = r.Reconcile(ctx, req)
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, p)).To(Succeed())
		return apimeta.FindStatusCondition(p.Status.Conditions, platformv1beta1.ConditionServing)
	}

	It("runs the pool's NIM image as a NIMService pinned to the verified digest, and serves once the NIM is Ready under baseModel", func() {
		class := nimClass()
		ns := newNS()
		artifact(ns, "nvcr.io/nim/meta/llama-3.2-1b-instruct:1.12.0", "oci://nvcr.io/nim/meta/llama-3.2-1b-instruct@"+digest)
		p := pool(ns, class.Name, nil)
		cond := reconcileTwice(p)
		Expect(cond.Reason).To(Equal("NIMServiceNotReady"))

		svc := &unstructured.Unstructured{}
		svc.SetGroupVersionKind(nim.NIMServiceGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "llama"}, svc)).To(Succeed())
		tag, _, _ := unstructured.NestedString(svc.Object, "spec", "image", "tag")
		Expect(tag).To(Equal("1.12.0@" + digest))
		auth, _, _ := unstructured.NestedString(svc.Object, "spec", "authSecret")
		Expect(auth).To(Equal("ngc-api"))
		Expect(svc.GetOwnerReferences()).To(ContainElement(HaveField("Name", "llama")), "removed with its pool")

		By("Ready, but serving another model name: the router would send the wrong one")
		Expect(unstructured.SetNestedField(svc.Object, map[string]any{"state": "Ready", "availableReplicas": int64(1),
			"model": map[string]any{"name": "meta/llama-3.2-3b-instruct", "clusterEndpoint": "10.0.0.1:8000", "externalEndpoint": ""},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready", "message": "",
				"lastTransitionTime": "2026-11-17T00:00:00Z"}}}, "status")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, svc)).To(Succeed())
		Expect(reconcileTwice(p).Reason).To(Equal("BaseModelMismatch"))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "llama"}, svc)).To(Succeed())
		Expect(unstructured.SetNestedField(svc.Object, "meta/llama-3.2-1b-instruct", "status", "model", "name")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, svc)).To(Succeed())
		cond = reconcileTwice(p)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(p.Status.ServingEndpoint).To(Equal("http://llama." + ns + ".svc.cluster.local:8000/v1"))
		Expect(p.Status.Replicas).To(Equal(int32(1)))
	})

	It("refuses what a NIM does not do, and a NIM image anywhere but on a nim class", func() {
		class := nimClass()
		ns := newNS()
		artifact(ns, "nvcr.io/nim/meta/llama-3.2-1b-instruct:1.12.0", "oci://nvcr.io/nim/meta/llama-3.2-1b-instruct@"+digest)
		p := pool(ns, class.Name, func(s *platformv1beta1.ModelPoolSpec) { s.Hardware = nil })
		cond := reconcileTwice(p)
		Expect(cond.Reason).To(Equal(reasonNIMUnsupported))
		Expect(cond.Message).To(ContainSubstring("runs on a GPU"))

		plain := newNS()
		artifact(plain, "nvcr.io/nim/meta/llama-3.2-1b-instruct:1.12.0", "oci://nvcr.io/nim/meta/llama-3.2-1b-instruct@"+digest)
		cond = reconcileTwice(pool(plain, "", nil))
		Expect(cond.Reason).To(Equal(reasonNIMUnsupported))
		Expect(cond.Message).To(ContainSubstring("provider nim"))

		By("a format image is exactly an oci source")
		bad := &platformv1beta1.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: plain},
			Spec: platformv1beta1.ModelArtifactSpec{Source: platformv1beta1.SourceRef{Type: "huggingface", Ref: "x/y"}, Format: "image"}}
		Expect(k8sClient.Create(ctx, bad)).To(MatchError(ContainSubstring("format image is exactly an oci source")))
	})
})
