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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/ray"
)

var _ = Describe("ModelPoolReconciler", func() {
	ctx := context.Background()
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	newVerifiedArtifact := func(name string) *platformv1alpha1.ModelArtifact {
		artifact := &platformv1alpha1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ModelArtifactSpec{
				Source: platformv1alpha1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
				Format: testArtifactFormat,
			},
		}
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
			Type: platformv1alpha1.ConditionVerified, Status: metav1.ConditionTrue, Reason: "TrustOnFirstUse",
		})
		apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
			Type: platformv1alpha1.ConditionLicenseApproved, Status: metav1.ConditionTrue, Reason: "LicenseAllowed",
		})
		Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, artifact) })
		return artifact
	}

	newPool := func(name, artifactRef, mode string) *platformv1alpha1.ModelPool {
		return &platformv1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ModelPoolSpec{
				BaseModel:   "qwen-0.5b",
				ArtifactRef: artifactRef,
				Autoscaling: platformv1alpha1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1alpha1.ModelPoolServing{Mode: mode},
			},
		}
	}

	It("reports ArtifactNotFound when the referenced ModelArtifact doesn't exist", func() {
		name := "no-artifact-" + randSuffix()
		pool := newPool(name, "does-not-exist-"+randSuffix(), "RayService")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req) // finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1alpha1.ConditionArtifactReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ArtifactNotFound"))
	})

	It("reports ArtifactNotVerified when the artifact exists but isn't Verified/LicenseApproved", func() {
		artifactName := "unverified-" + randSuffix()
		artifact := &platformv1alpha1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ModelArtifactSpec{
				Source: platformv1alpha1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
				Format: testArtifactFormat,
			},
		}
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, artifact) })

		name := "unverified-pool-" + randSuffix()
		pool := newPool(name, artifactName, "RayService")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1alpha1.ConditionArtifactReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ArtifactNotVerified"))
	})

	It("builds a Standalone Deployment+Service once the artifact is verified", func() {
		artifact := newVerifiedArtifact("standalone-artifact-" + randSuffix())
		name := "standalone-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("Qwen/Qwen2.5-0.5B-Instruct"))

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, svc)).To(Succeed())

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.ServingEndpoint).To(ContainSubstring(name + "-standalone"))
		// envtest runs no kubelet/Deployment controller, so ReadyReplicas never becomes
		// non-zero here — Serving=False/DeploymentNotReady is the correct, honestly
		// reported state; the pod actually going Ready is verified live against a real
		// cluster, not here.
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1alpha1.ConditionServing)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("DeploymentNotReady"))
	})

	It("builds a RayService once the artifact is verified", func() {
		artifact := newVerifiedArtifact("rayservice-artifact-" + randSuffix())
		name := "rayservice-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "RayService")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		rs := &unstructured.Unstructured{}
		rs.SetGroupVersionKind(ray.RayServiceGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, rs)).To(Succeed())
		serveConfigV2, found, _ := unstructured.NestedString(rs.Object, "spec", "serveConfigV2")
		Expect(found).To(BeTrue())
		Expect(serveConfigV2).To(ContainSubstring("Qwen/Qwen2.5-0.5B-Instruct"))

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1alpha1.ConditionServing)
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown), "KubeRay isn't running in envtest, so no status.conditions ever appear")
		Expect(cond.Reason).To(Equal("RayServiceStatusUnknown"))
	})

	It("blocks deletion while a ManagedAgent still references the pool (PoolInUse), then allows it once dereferenced", func() {
		artifact := newVerifiedArtifact("inuse-artifact-" + randSuffix())
		name := "inuse-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "RayService")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		ma := &platformv1alpha1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "consumer-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ManagedAgentSpec{
				Harness: platformv1alpha1.HarnessSpec{Type: platformv1alpha1.HarnessTypeCustom, Image: testHarnessEchoImage},
				Model: platformv1alpha1.ModelSpec{
					Backend: platformv1alpha1.ModelBackendVLLM, ModelPoolRef: name,
					Hardware: &platformv1alpha1.HardwareSpec{Accelerator: "none"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed(), "PoolInUse must keep the finalizer, not let the object be removed")
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1alpha1.ConditionServing)
		Expect(cond.Reason).To(Equal("PoolInUse"))

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(HaveOccurred(), "the pool should be gone once no ManagedAgent references it")
	})
})
