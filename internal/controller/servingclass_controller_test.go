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
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/aibrix"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/litellm"
)

var _ = Describe("ServingClass and the pools it serves (M61)", func() {
	ctx := context.Background()

	newClass := func(name string, a *platformv1beta1.ServingClassAIBrix) *platformv1beta1.ServingClass {
		class := &platformv1beta1.ServingClass{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.ServingClassSpec{Provider: platformv1beta1.ServingProviderAIBrix, AIBrix: a}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		r := &ServingClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, class)).To(Succeed())
		return class
	}

	It("is Ready where AIBrix's APIs are served, and refuses a provider change or a block that does not match", func() {
		class := newClass("aibrix-"+randSuffix(), &platformv1beta1.ServingClassAIBrix{Adapters: true, Autoscaler: platformv1beta1.AIBrixAutoscalerKPA})
		Expect(apimeta.IsStatusConditionTrue(class.Status.Conditions, "Ready")).To(BeTrue(),
			"envtest serves AIBrix's ModelAdapter and PodAutoscaler CRDs (test/crds/external)")

		bad := &platformv1beta1.ServingClass{ObjectMeta: metav1.ObjectMeta{Name: "nob-" + randSuffix()},
			Spec: platformv1beta1.ServingClassSpec{Provider: platformv1beta1.ServingProviderAIBrix}}
		Expect(k8sClient.Create(ctx, bad)).To(MatchError(ContainSubstring("set exactly the block matching provider")))
	})

	It("serves a pool's adapters through AIBrix and routes each loaded one to its own Service, under the pool's namespace", func() {
		class := newClass("aibrix-"+randSuffix(), &platformv1beta1.ServingClassAIBrix{Adapters: true})
		base := newVerifiedArtifactNamed("base-" + randSuffix())
		lora := newVerifiedArtifactNamed("lora-" + randSuffix())
		lora.Status.URI = "s3://models/" + testDefaultNamespace + "/" + lora.Name
		Expect(k8sClient.Status().Update(ctx, lora)).To(Succeed())

		// The chart's store credentials in the system namespace, which the reconciler copies.
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultSystemNamespace}})
		if err := k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: defaultModelStoreSecret, Namespace: defaultSystemNamespace},
			StringData: map[string]string{"accessKeyId": "minioadmin", "secretAccessKey": "minioadmin123"}}); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), err.Error())
		}

		name := "lora-pool-" + randSuffix()
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: base.Name,
				Adapters:    []platformv1beta1.ModelPoolAdapter{{Name: "sql", ArtifactRef: lora.Name}},
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", ClassName: class.Name}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		router, registered := fakeLiteLLMModelServer()
		defer router.Close()
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: newTestApplier(),
			LiteLLM: litellm.NewClient(router.URL, "sk-test", nil), ModelStoreEndpoint: "http://minio.agentidp-system.svc:9000"}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		tmpl := dep.Spec.Template
		Expect(tmpl.Labels).To(HaveKeyWithValue(aibrix.ModelNameLabel, name))
		Expect(tmpl.Labels).To(HaveKeyWithValue(aibrix.AdapterEnabledLabel, "true"))
		Expect(dep.Spec.Selector.MatchLabels).NotTo(HaveKey(aibrix.ModelNameLabel), "the selector is untouched")
		Expect(tmpl.Spec.Containers).To(HaveLen(2))
		Expect(tmpl.Spec.Containers[0].Args).To(ContainElement("--enable-lora"))
		Expect(tmpl.Spec.Containers[1].Name).To(Equal(aibrix.RuntimeContainerName))
		Expect(tmpl.Spec.Containers[1].Env).To(ContainElement(HaveField("Name", "AWS_ENDPOINT_URL_S3")))

		ma := &unstructured.Unstructured{}
		ma.SetGroupVersionKind(aibrix.ModelAdapterGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-sql"}, ma)).To(Succeed())
		url, _, _ := unstructured.NestedString(ma.Object, "spec", "artifactURL")
		Expect(url).To(Equal(lora.Status.URI+"/"), "a directory, as AIBrix's runtime reads one")
		Expect(metav1.IsControlledBy(ma, pool)).To(BeTrue())

		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: "agentidp-modelpool-" + name}, np)).To(Succeed())
		Expect(np.Spec.Ingress[len(np.Spec.Ingress)-1].From[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue("kubernetes.io/metadata.name", "aibrix-system"))

		By("the pool Serving and AIBrix reporting the adapter loaded registers it as its own router model")
		dep.Status.ReadyReplicas, dep.Status.Replicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_ = unstructured.SetNestedStringSlice(ma.Object, []string{name + "-standalone-abc"}, "status", "instances")
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.LoadedAdapters).To(Equal([]string{"sql"}))
		want := litellm.PoolAdapterModelName(testDefaultNamespace, name, "sql")
		Expect(*registered).To(HaveKey(want))
		Expect((*registered)[want]["model"]).To(Equal("openai/" + name + "-sql"))
		Expect((*registered)[want]["api_base"]).To(Equal("http://" + name + "-sql." + testDefaultNamespace + ".svc.cluster.local:8000/v1"))

		By("removing the adapter from the pool deletes its ModelAdapter and its route")
		pool.Spec.Adapters = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-sql"}, ma)).NotTo(Succeed())
		Expect(*registered).NotTo(HaveKey(want))
	})

	It("scales a pool with an AIBrix PodAutoscaler in place of its HPA, and says why adapters without a class are not served", func() {
		class := newClass("aibrix-"+randSuffix(), &platformv1beta1.ServingClassAIBrix{Autoscaler: platformv1beta1.AIBrixAutoscalerNone})
		base := newVerifiedArtifactNamed("base-" + randSuffix())
		name := "kpa-pool-" + randSuffix()
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: base.Name,
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 3, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", ClassName: class.Name}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: newTestApplier()}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		hpaKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}
		Expect(k8sClient.Get(ctx, hpaKey, &autoscalingv2.HorizontalPodAutoscaler{})).To(Succeed(), "autoscaler None: the pool's own HPA")

		By("the class switching to KPA on the live pool")
		class.Spec.AIBrix.Autoscaler = platformv1beta1.AIBrixAutoscalerKPA
		Expect(k8sClient.Update(ctx, class)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		pa := &unstructured.Unstructured{}
		pa.SetGroupVersionKind(aibrix.PodAutoscalerGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, pa)).To(Succeed())
		strategy, _, _ := unstructured.NestedString(pa.Object, "spec", "scalingStrategy")
		Expect(strategy).To(Equal("KPA"))
		Expect(k8sClient.Get(ctx, hpaKey, &autoscalingv2.HorizontalPodAutoscaler{})).NotTo(Succeed(),
			"the pool's HPA goes: two autoscalers on one Deployment fight")

		By("a Standalone pool naming adapters but no class serves its base model and says why")
		plain := "plain-" + randSuffix()
		other := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: plain, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: base.Name,
				Adapters:    []platformv1beta1.ModelPoolAdapter{{Name: "sql", ArtifactRef: "x"}},
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone"}},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, other) })
		oreq := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: plain}}
		_, _ = r.Reconcile(ctx, oreq)
		_, err = r.Reconcile(ctx, oreq)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, oreq.NamespacedName, other)).To(Succeed())
		c := apimeta.FindStatusCondition(other.Status.Conditions, conditionServingClassReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("AdaptersUnsupported"))
	})

	It("offloads a pool's KV cache to host memory with AIBrix's connector, and stops when the class does", func() {
		class := newClass("aibrix-"+randSuffix(), &platformv1beta1.ServingClassAIBrix{KVCache: &platformv1beta1.ServingClassAIBrixKVCache{
			EngineImage: "aibrix/vllm-openai:kv", HostMemoryGiB: 4,
			Shared: &platformv1beta1.ServingClassAIBrixSharedKVCache{Size: resource.MustParse("20Gi"), AccessMode: "ReadWriteOnce", Ingestion: "All"}}})
		Expect(apimeta.IsStatusConditionTrue(class.Status.Conditions, "Ready")).To(BeTrue(), "host-memory offload needs no AIBrix API")
		base := newVerifiedArtifactNamed("base-" + randSuffix())
		name := "kv-pool-" + randSuffix()
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: base.Name,
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", ClassName: class.Name}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: newTestApplier()}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		var engine *corev1.Container
		for i := range dep.Spec.Template.Spec.Containers {
			if dep.Spec.Template.Spec.Containers[i].Name == vllmstandalone.ContainerName {
				engine = &dep.Spec.Template.Spec.Containers[i]
			}
		}
		Expect(engine).NotTo(BeNil())
		Expect(engine.Image).To(Equal("aibrix/vllm-openai:kv"))
		Expect(engine.Args).To(ContainElement("--kv-transfer-config"))
		Expect(engine.Env).To(ContainElements(corev1.EnvVar{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_CAPACITY_GB", Value: "4"},
			corev1.EnvVar{Name: "AIBRIX_KV_CACHE_OL_L2_CACHE_BACKEND", Value: "SHFS"}))
		claim := &corev1.PersistentVolumeClaim{}
		claimKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-kvcache"}
		Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed(), "the pool's shared cache claim")
		Expect(claim.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}))
		Expect(metav1.IsControlledBy(claim, pool) || len(claim.OwnerReferences) == 1).To(BeTrue(), "the pool owns it")

		By("the class dropping kvCache")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, class)).To(Succeed())
		class.Spec.AIBrix.KVCache = nil
		Expect(k8sClient.Update(ctx, class)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, claimKey, claim)) || !claim.DeletionTimestamp.IsZero()).To(BeTrue(),
			"the claim goes with the class's shared cache")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name == vllmstandalone.ContainerName {
				Expect(c.Image).NotTo(Equal("aibrix/vllm-openai:kv"), "the operator's vLLM image again")
				Expect(c.Args).NotTo(ContainElement("--kv-transfer-config"))
			}
		}
	})

	It("refuses a class on a pool that is not Standalone vLLM, and a class change", func() {
		base := newVerifiedArtifactNamed("base-" + randSuffix())
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: "ray-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: base.Name,
				Serving: platformv1beta1.ModelPoolServing{Mode: "RayService", ClassName: "x"}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("serving.className needs serving.mode Standalone with engine vllm")))
		pool.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", ClassName: "a"}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		pool.Spec.Serving.ClassName = "b"
		Expect(k8sClient.Update(ctx, pool)).To(MatchError(ContainSubstring("serving.className cannot be added, removed or changed")))
	})
})

// newVerifiedArtifactNamed is a Verified and LicenseApproved ModelArtifact in the default namespace.
func newVerifiedArtifactNamed(name string) *platformv1beta1.ModelArtifact {
	ctx := context.Background()
	artifact := &platformv1beta1.ModelArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
		Spec: platformv1beta1.ModelArtifactSpec{
			Source: platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
			Format: testArtifactFormat,
		},
	}
	Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
	apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
		Type: platformv1beta1.ConditionVerified, Status: metav1.ConditionTrue, Reason: "TrustOnFirstUse"})
	apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
		Type: platformv1beta1.ConditionLicenseApproved, Status: metav1.ConditionTrue, Reason: "LicenseAllowed"})
	Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, artifact) })
	return artifact
}

// newTestApplier is an Applier on the envtest client.
func newTestApplier() *Applier {
	return &Applier{Client: k8sClient, Scheme: k8sClient.Scheme()}
}
