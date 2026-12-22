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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/inference"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/ray"
)

var _ = Describe("ModelPoolReconciler", func() {
	ctx := context.Background()
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	newVerifiedArtifact := func(name string) *platformv1beta1.ModelArtifact {
		artifact := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
				Format: testArtifactFormat,
			},
		}
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
			Type: platformv1beta1.ConditionVerified, Status: metav1.ConditionTrue, Reason: "TrustOnFirstUse",
		})
		apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{
			Type: platformv1beta1.ConditionLicenseApproved, Status: metav1.ConditionTrue, Reason: "LicenseAllowed",
		})
		Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, artifact) })
		return artifact
	}

	newPool := func(name, artifactRef, mode string) *platformv1beta1.ModelPool {
		return &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{
				BaseModel:   "qwen-0.5b",
				ArtifactRef: artifactRef,
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: mode},
			},
		}
	}
	reconcileTwice := func(name string) *ModelPoolReconciler {
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		return r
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
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionArtifactReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ArtifactNotFound"))
	})

	It("reports ArtifactNotVerified when the artifact exists but isn't Verified/LicenseApproved", func() {
		artifactName := "unverified-" + randSuffix()
		artifact := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: artifactName, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"},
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
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionArtifactReady)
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
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("DeploymentNotReady"))
	})

	It("claims a Standalone pool's GPU from the DRA driver when GPUs are allocated by DRA, and refuses a shared GPU there", func() {
		artifact := newVerifiedArtifact("dra-artifact-" + randSuffix())
		name := "dra-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier, GPUAllocation: hardware.AllocationDRA}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		tmpl := &resourcev1.ResourceClaimTemplate{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-gpu"}, tmpl)).To(Succeed())
		Expect(tmpl.Spec.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression).To(ContainSubstring(`"NVIDIA L4"`))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		podSpec := dep.Spec.Template.Spec
		Expect(podSpec.ResourceClaims).To(HaveLen(1))
		Expect(*podSpec.ResourceClaims[0].ResourceClaimTemplateName).To(Equal(name + "-gpu"))
		Expect(podSpec.Containers[0].Resources.Limits).NotTo(HaveKey(corev1.ResourceName("nvidia.com/gpu")))

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "timeslice", Count: 1}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		Expect(cond.Reason).To(Equal("UnsupportedHardware"))
		Expect(cond.Message).To(ContainSubstring("fractional"))
	})

	It("serves a KAI GPU share only where KAI schedules serving pods, on a Standalone pool", func() {
		artifact := newVerifiedArtifact("kai-share-artifact-" + randSuffix())
		name := "kai-share-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "kai", GPUFraction: "0.5", Count: 1}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		serving := func(r *ModelPoolReconciler) *metav1.Condition {
			_, _ = r.Reconcile(ctx, req)
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
			return apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		}

		cond := serving(&ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier})
		Expect(cond.Reason).To(Equal("UnsupportedHardware"))
		Expect(cond.Message).To(ContainSubstring("KAI does not schedule serving pods here"))

		queue := &unstructured.Unstructured{}
		queue.SetGroupVersionKind(kai.QueueGVK)
		queue.SetName("kai-share-" + randSuffix())
		Expect(unstructured.SetNestedField(queue.Object, map[string]any{}, "spec", "resources")).To(Succeed())
		Expect(k8sClient.Create(ctx, queue)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, queue) })
		cond = serving(&ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			ServingScheduler: kai.ServingSchedulerKAI, KAIDefaultQueue: queue.GetName()})
		Expect(cond.Reason).NotTo(Equal("UnsupportedHardware"))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue("gpu-fraction", "0.5"))
		Expect(dep.Spec.Template.Spec.SchedulerName).To(Equal(kai.SchedulerName))
		Expect(dep.Spec.Template.Spec.Containers[0].Resources.Limits).NotTo(HaveKey(corev1.ResourceName("nvidia.com/gpu")))
	})

	It("scales a Standalone pool with an HPA when maxReplicas lies above its floor, without resetting replicas on the way in, and drops the HPA on the way out", func() {
		artifact := newVerifiedArtifact("hpa-artifact-" + randSuffix())
		name := "hpa-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MinReplicas: 2, MaxReplicas: 2, TargetQueueDepth: 4}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}

		reconcileTwice(name)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)), "a fixed pool's Deployment runs its floor")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &autoscalingv2.HorizontalPodAutoscaler{}))).To(BeTrue(), "max == floor: nothing to scale")

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, pool)).To(Succeed())
		pool.Spec.Autoscaling.MaxReplicas = 4
		pool.Spec.Autoscaling.TargetCPUUtilizationPercentage = ptr.To(int32(60))
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileTwice(name)
		hpa := &autoscalingv2.HorizontalPodAutoscaler{}
		Expect(k8sClient.Get(ctx, key, hpa)).To(Succeed())
		Expect(hpa.Spec.ScaleTargetRef.Name).To(Equal(key.Name))
		Expect(*hpa.Spec.MinReplicas).To(Equal(int32(2)))
		Expect(hpa.Spec.MaxReplicas).To(Equal(int32(4)))
		Expect(*hpa.Spec.Metrics[0].Resource.Target.AverageUtilization).To(Equal(int32(60)))
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)), "the pool's apply let go of replicas without the Deployment snapping to 1")
		Expect(ownsReplicas(dep.ManagedFields, platformv1beta1.FieldManager)).To(BeFalse(), "the HPA sets replicas now")
		Expect(ownsReplicas(dep.ManagedFields, replicasHandoffFieldManager)).To(BeTrue())

		// The HPA scales (an Update, as the HPA controller makes): the pool's next reconcile leaves it.
		dep.Spec.Replicas = ptr.To(int32(3))
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		reconcileTwice(name)
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(3)))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, pool)).To(Succeed())
		pool.Spec.Autoscaling.MaxReplicas = 2
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileTwice(name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &autoscalingv2.HorizontalPodAutoscaler{}))).To(BeTrue(), "back to fixed: the HPA goes")
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)), "and the pool's floor is applied again")
	})

	It("scales a QueueDepth pool with a KEDA ScaledObject on its engine's queue in place of the HPA, scrapeable and scraped, and switches back", func() {
		artifact := newVerifiedArtifact("queue-artifact-" + randSuffix())
		name := "queue-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 3, TargetQueueDepth: 2, Metric: platformv1beta1.AutoscalingMetricQueueDepth}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}
		scaledObject := func() (*unstructured.Unstructured, error) {
			so := &unstructured.Unstructured{}
			so.SetGroupVersionKind(scaledObjectGVK)
			return so, k8sClient.Get(ctx, key, so)
		}

		reconcileTwice(name)
		so, err := scaledObject()
		Expect(err).NotTo(HaveOccurred())
		Expect(so.Object["spec"]).To(And(
			HaveKeyWithValue("minReplicaCount", BeNumerically("==", 1)),
			HaveKeyWithValue("maxReplicaCount", BeNumerically("==", 3)),
			HaveKeyWithValue("scaleTargetRef", HaveKeyWithValue("name", key.Name))))
		trigger := so.Object["spec"].(map[string]any)["triggers"].([]any)[0].(map[string]any)
		Expect(trigger["type"]).To(Equal("prometheus"))
		Expect(trigger["metadata"]).To(And(
			HaveKeyWithValue("serverAddress", defaultPrometheusAddress),
			HaveKeyWithValue("threshold", "2"),
			HaveKeyWithValue("query", ContainSubstring(`vllm:num_requests_(waiting|running)`))))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &autoscalingv2.HorizontalPodAutoscaler{}))).To(BeTrue(), "KEDA runs the HPA, not the pool")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue("prometheus.io/scrape", "true"))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: netpolicy.ModelPoolPolicyName(name)}, np)).To(Succeed())
		Expect(np.Spec.Ingress[0].From).To(ContainElement(HaveField("NamespaceSelector.MatchLabels", HaveKeyWithValue("kubernetes.io/metadata.name", defaultPrometheusNamespace))))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, pool)).To(Succeed())
		pool.Spec.Autoscaling.Metric = platformv1beta1.AutoscalingMetricCPU
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileTwice(name)
		_, err = scaledObject()
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "back to CPU: the ScaledObject goes")
		Expect(k8sClient.Get(ctx, key, &autoscalingv2.HorizontalPodAutoscaler{})).To(Succeed())
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Annotations).NotTo(HaveKey("prometheus.io/scrape"))
	})

	It("admits Prometheus to every pool while efficiency reports are on, without touching the pods", func() {
		artifact := newVerifiedArtifact("efficiency-artifact-" + randSuffix())
		name := "efficiency-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		reconciled := func(enabled bool) ([]networkingv1.NetworkPolicyPeer, corev1.PodTemplateSpec) {
			r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier, EfficiencyEnabled: enabled}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
			_, _ = r.Reconcile(ctx, req) // finalizer
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			np := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: netpolicy.ModelPoolPolicyName(name)}, np)).To(Succeed())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
			return np.Spec.Ingress[0].From, dep.Spec.Template
		}
		prometheus := HaveField("NamespaceSelector.MatchLabels", HaveKeyWithValue("kubernetes.io/metadata.name", defaultPrometheusNamespace))

		callers, template := reconciled(false)
		Expect(callers).NotTo(ContainElement(And(HaveField("NamespaceSelector", Not(BeNil())), prometheus)))
		withReports, sameTemplate := reconciled(true)
		Expect(withReports).To(HaveLen(len(callers) + 1))
		Expect(withReports).To(ContainElement(And(HaveField("NamespaceSelector", Not(BeNil())), prometheus)))
		Expect(sameTemplate).To(Equal(template), "a changed template would restart every pool")
		callers, _ = reconciled(false)
		Expect(callers).To(HaveLen(len(withReports) - 1))
	})

	It("refuses QueueDepth for an engine that exports no queue metric", func() {
		pool := newPool("queue-ollama-"+randSuffix(), "any-artifact", "Standalone")
		pool.Spec.Serving.Engine = platformv1beta1.ServingEngineOllama
		pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MaxReplicas: 2, Metric: platformv1beta1.AutoscalingMetricQueueDepth}
		err := k8sClient.Create(ctx, pool)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("autoscaling.metric QueueDepth needs serving.mode Standalone with engine vllm or sglang"))
	})

	It("builds an Ollama Standalone Deployment that pulls the artifact's model, and registers the pool in the router once Serving", func() {
		artifact := newVerifiedArtifact("ollama-artifact-" + randSuffix())
		name := "ollama-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Serving.Engine = platformv1beta1.ServingEngineOllama
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		router, registered := fakeLiteLLMModelServer()
		defer router.Close()
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			LiteLLM: litellm.NewClient(router.URL, "sk-test", nil)}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		c := dep.Spec.Template.Spec.Containers[0]
		Expect(c.Image).To(HavePrefix("ollama/ollama:"))
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "OLLAMA_PULL_MODEL", Value: "hf.co/Qwen/Qwen2.5-0.5B-Instruct"}),
			"a Hugging Face artifact ref is pulled in Ollama's hf.co form")
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "OLLAMA_SERVED_MODEL", Value: "qwen-0.5b"}))

		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: "agentidp-modelpool-" + name}, np)).To(Succeed())
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(platformv1beta1.LabelModelPool, name))
		Expect(dep.Spec.Template.Labels).To(HaveKeyWithValue(platformv1beta1.LabelModelPool, name), "the pods must carry what the policy selects")
		Expect(np.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(11434))

		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.ServingEndpoint).To(HaveSuffix(":11434/v1"))
		Expect(pool.Status.LiteLLMModelName).To(BeEmpty(), "not registered before the pool is Serving")
		Expect(*registered).To(BeEmpty())

		By("the Deployment reporting a ready replica (what a kubelet would do) makes the pool Serving and registered")
		dep.Status.ReadyReplicas = 1
		dep.Status.Replicas = 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(pool.Status.Conditions, platformv1beta1.ConditionServing)).To(BeTrue())
		Expect(apimeta.IsStatusConditionTrue(pool.Status.Conditions, platformv1beta1.ConditionRouterRegistered)).To(BeTrue())
		want := litellm.PoolModelName(testDefaultNamespace, name)
		Expect(pool.Status.LiteLLMModelName).To(Equal(want))
		Expect(*registered).To(HaveKey(want))
		Expect((*registered)[want]["api_base"]).To(Equal(pool.Status.ServingEndpoint))
		Expect((*registered)[want]["model"]).To(Equal("openai/qwen-0.5b"))

		By("deleting the pool deregisters it")
		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(*registered).NotTo(HaveKey(want))
	})

	It("syncs an onboarded artifact from the model store into the pool's cache PVC with the store's credentials", func() {
		artifact := newVerifiedArtifact("stored-artifact-" + randSuffix())
		artifact.Status.URI = "s3://models/" + testDefaultNamespace + "/" + artifact.Name
		Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())

		// The chart's credentials Secret in the system namespace, which the reconciler copies.
		systemNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultSystemNamespace}}
		_ = k8sClient.Create(ctx, systemNS)
		creds := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: defaultModelStoreSecret, Namespace: defaultSystemNamespace},
			StringData: map[string]string{"accessKeyId": "minioadmin", "secretAccessKey": "minioadmin123"}}
		if err := k8sClient.Create(ctx, creds); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), err.Error())
		}

		name := "stored-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Storage = &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("5Gi")}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		reconcileTwice(name)

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		spec := dep.Spec.Template.Spec
		Expect(spec.InitContainers).To(HaveLen(1))
		Expect(spec.InitContainers[0].Command[2]).To(ContainSubstring("rclone copy --quiet \"store:models/" + testDefaultNamespace + "/" + artifact.Name + "\""))
		Expect(spec.Containers[0].Args).To(ContainElement("/models/"+artifact.Name), "vLLM loads the synced directory, not the Hugging Face repo")
		var cache *corev1.Volume
		for i := range spec.Volumes {
			if spec.Volumes[i].Name == "model-cache" {
				cache = &spec.Volumes[i]
			}
		}
		Expect(cache).NotTo(BeNil())
		Expect(cache.PersistentVolumeClaim.ClaimName).To(Equal(name + "-cache"))

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-cache"}, pvc)).To(Succeed())
		Expect(pvc.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteOnce))
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("5Gi"))

		copied := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: "agentidp-model-store"}, copied)).To(Succeed())
		Expect(string(copied.Data["accessKeyId"])).To(Equal("minioadmin"))
	})

	It("reports RouterDisabled instead of registering when the operator runs without LiteLLM", func() {
		artifact := newVerifiedArtifact("norouter-artifact-" + randSuffix())
		name := "norouter-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		r := reconcileTwice(name)
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		dep.Status.ReadyReplicas = 1
		dep.Status.Replicas = 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionRouterRegistered)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("RouterDisabled"))
		Expect(pool.Status.LiteLLMModelName).To(BeEmpty())
	})

	It("builds an SGLang Standalone Deployment+Service for engine=sglang, and switches engines in place", func() {
		artifact := newVerifiedArtifact("sglang-artifact-" + randSuffix())
		name := "sglang-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Serving.Engine = platformv1beta1.ServingEngineSGLang
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		reconcileTwice(name)

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		c := dep.Spec.Template.Spec.Containers[0]
		Expect(c.Name).To(Equal("sglang"))
		Expect(c.Args).To(ContainElements("--model-path", "Qwen/Qwen2.5-0.5B-Instruct", "--device", "cpu"))
		Expect(c.ReadinessProbe.HTTPGet.Path).To(Equal("/ready"))
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(30000)))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, pool)).To(Succeed())
		Expect(pool.Status.ServingEndpoint).To(Equal("http://" + name + "-standalone." + testDefaultNamespace + ".svc.cluster.local:30000/v1"))

		By("switching the engine back to vllm updates the one Deployment in place")
		pool.Spec.Serving.Engine = platformv1beta1.ServingEngineVLLM
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconcileTwice(name)
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(dep.Spec.Template.Spec.Containers[0].Name).To(Equal("vllm"))
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8000)))
	})

	It("routes a pool through an InferencePool on the Gateway only once that path is whole, keeps serving on its Service until then, and goes back cleanly", func() {
		artifact := newVerifiedArtifact("ip-artifact-" + randSuffix())
		name := "ip-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		router, registered := fakeLiteLLMModelServer()
		defer router.Close()
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			LiteLLM: litellm.NewClient(router.URL, "sk-test", nil), GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		get := func(gvk schema.GroupVersionKind, objName string) *unstructured.Unstructured {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvk)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: objName}, u)).To(Succeed(), objName)
			return u
		}
		ip := get(inference.InferencePoolGVK, name)
		Expect(ip.GetOwnerReferences()).To(HaveLen(1))
		selector, _, _ := unstructured.NestedStringMap(ip.Object, "spec", "selector", "matchLabels")
		Expect(selector).To(Equal(map[string]string{platformv1beta1.LabelModelPool: name}))
		get(gateway.HTTPRouteGVK, inference.RouteName(name))
		get(gateway.AgentgatewayPolicyGVK, inference.AuthPolicyName(name))
		epp := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.EPPName(name)}, epp)).To(Succeed())
		key := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.APIKeySecretName(name)}, key)).To(Succeed())
		routeKey := string(key.Data[inference.APIKeySecretKey])
		Expect(routeKey).To(HavePrefix("sk-pool-"))
		apiServer := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.EPPName(name) + "-apiserver"}, apiServer)).To(Succeed())
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: "agentidp-modelpool-" + name}, np)).To(Succeed())
		Expect(np.Spec.Ingress[0].From).To(ContainElement(HaveField("PodSelector.MatchLabels", HaveKeyWithValue(gateway.PodLabelGatewayName, "agentidp-gateway"))),
			"the gateway proxy calls the replicas the picker chose")

		By("the replicas Ready but the Gateway path not yet accepted: Serving on the pool's Service")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		dep.Status.ReadyReplicas, dep.Status.Replicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(pool.Status.Conditions, platformv1beta1.ConditionServing)).To(BeTrue())
		Expect(apimeta.FindStatusCondition(pool.Status.Conditions, conditionInferencePoolRouted)).To(HaveField("Status", metav1.ConditionFalse))
		Expect(pool.Status.ServingEndpoint).To(HaveSuffix(":8000/v1"))
		want := litellm.PoolModelName(testDefaultNamespace, name)
		Expect((*registered)[want]["api_base"]).To(Equal(pool.Status.ServingEndpoint))

		By("the picker Ready and the Gateway accepting pool, route and policy: the router calls the pool there, with its key")
		epp.Status.ReadyReplicas, epp.Status.Replicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, epp)).To(Succeed())
		accepted := []any{map[string]any{"type": "Accepted", "status": "True", "reason": "Accepted", "message": "", "lastTransitionTime": "2026-10-20T00:00:00Z"},
			map[string]any{"type": "ResolvedRefs", "status": "True", "reason": "ResolvedRefs", "message": "", "lastTransitionTime": "2026-10-20T00:00:00Z"}}
		parent := map[string]any{"parentRef": map[string]any{"name": "agentidp-gateway", "namespace": "agentidp-system"}, "controllerName": "agentgateway.dev/agentgateway", "conditions": accepted}
		ip = get(inference.InferencePoolGVK, name)
		Expect(unstructured.SetNestedSlice(ip.Object, []any{parent}, "status", "parents")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, ip)).To(Succeed())
		rt := get(gateway.HTTPRouteGVK, inference.RouteName(name))
		Expect(unstructured.SetNestedSlice(rt.Object, []any{parent}, "status", "parents")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())
		pol := get(gateway.AgentgatewayPolicyGVK, inference.AuthPolicyName(name))
		attached := []any{map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "message": "", "lastTransitionTime": "2026-10-20T00:00:00Z"},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "message": "", "lastTransitionTime": "2026-10-20T00:00:00Z"}}
		Expect(unstructured.SetNestedSlice(pol.Object, []any{map[string]any{"ancestorRef": map[string]any{"name": "agentidp-gateway"},
			"controllerName": "agentgateway.dev/agentgateway", "conditions": attached}}, "status", "ancestors")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, pol)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(pool.Status.Conditions, conditionInferencePoolRouted)).To(BeTrue())
		Expect(pool.Status.ServingEndpoint).To(Equal(inference.Endpoint("agentidp-gateway", "agentidp-system", testDefaultNamespace, name)))
		Expect(pool.Status.InferencePool).To(Equal(name))
		Expect((*registered)[want]["api_base"]).To(Equal(pool.Status.ServingEndpoint))
		Expect((*registered)[want]["api_key"]).To(Equal(routeKey), "the router presents the pool's route key, which the Gateway checks")

		By("back to the Service: the Gateway objects go, and the router calls the Service again")
		pool.Spec.Routing.Mode = platformv1beta1.RoutingModeService
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.InferencePool).To(BeEmpty())
		Expect(pool.Status.ServingEndpoint).To(HaveSuffix(":8000/v1"))
		Expect((*registered)[want]["api_base"]).To(Equal(pool.Status.ServingEndpoint))
		for _, gone := range []client.Object{&appsv1.Deployment{}, &corev1.Secret{}} {
			n := inference.EPPName(name)
			if _, ok := gone.(*corev1.Secret); ok {
				n = inference.APIKeySecretName(name)
			}
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: n}, gone))).To(BeTrue(), n)
		}
		ipGone := &unstructured.Unstructured{}
		ipGone.SetGroupVersionKind(inference.InferencePoolGVK)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, ipGone))).To(BeTrue())
	})

	It("refuses InferencePool routing where no endpoint picker can work, and a canary that cannot answer to its primary's name", func() {
		for msg, mutate := range map[string]func(*platformv1beta1.ModelPool){
			"needs serving.mode Standalone with engine vllm or sglang": func(p *platformv1beta1.ModelPool) {
				p.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineOllama}
			},
			"routing.canaryOf needs routing.mode InferencePool": func(p *platformv1beta1.ModelPool) {
				p.Spec.Routing = platformv1beta1.ModelPoolRouting{CanaryOf: &platformv1beta1.ModelPoolCanary{ModelPoolRef: "primary", WeightPercent: 10}}
			},
			"serving.disaggregation needs serving.mode Standalone, engine vllm, routing.mode InferencePool and a GPU": func(p *platformv1beta1.ModelPool) {
				p.Spec.Serving.Disaggregation = &platformv1beta1.ModelPoolDisaggregation{PrefillReplicas: 1, DecodeReplicas: 1}
			},
			"serving.disaggregation sizes its replicas itself": func(p *platformv1beta1.ModelPool) {
				p.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
				p.Spec.Serving.Disaggregation = &platformv1beta1.ModelPoolDisaggregation{PrefillReplicas: 1, DecodeReplicas: 1}
				p.Spec.Autoscaling.MaxReplicas = 3
			},
			"routing.objectives needs routing.mode InferencePool": func(p *platformv1beta1.ModelPool) {
				p.Spec.Routing = platformv1beta1.ModelPoolRouting{Objectives: []platformv1beta1.ModelPoolObjective{{Name: "batch", Priority: -1}}}
			},
			"routing.canaryOf needs engine vllm": func(p *platformv1beta1.ModelPool) {
				p.Spec.Serving.Engine = platformv1beta1.ServingEngineSGLang
				p.Spec.Routing.CanaryOf = &platformv1beta1.ModelPoolCanary{ModelPoolRef: "primary", WeightPercent: 10}
			},
		} {
			p := newPool("ip-bad-"+randSuffix(), "any", "Standalone")
			p.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool}
			mutate(p)
			err := k8sClient.Create(ctx, p)
			Expect(err).To(HaveOccurred(), msg)
			Expect(err.Error()).To(ContainSubstring(msg))
		}
	})

	It("renders each routing objective as an InferenceObjective on the pool's InferencePool, registers it as a model that names it, and removes one it drops", func() {
		artifact := newVerifiedArtifact("obj-artifact-" + randSuffix())
		name := "obj-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool,
			Objectives: []platformv1beta1.ModelPoolObjective{{Name: "critical", Priority: 10}, {Name: "batch", Priority: -1}}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		router, registered := fakeLiteLLMModelServer()
		defer router.Close()
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			LiteLLM: litellm.NewClient(router.URL, "sk-test", nil), GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		objective := func(o string) (*unstructured.Unstructured, error) {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(inference.InferenceObjectiveGVK)
			return u, k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.ObjectiveName(name, o)}, u)
		}
		batch, err := objective("batch")
		Expect(err).NotTo(HaveOccurred())
		Expect(batch.Object["spec"]).To(And(HaveKeyWithValue("priority", BeNumerically("==", -1)),
			HaveKeyWithValue("poolRefs", ConsistOf(HaveKeyWithValue("name", name)))))
		Expect(batch.GetOwnerReferences()).To(HaveLen(1))

		By("Serving: each objective is a router model of its own, the pool's upstream with the objective's header")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, dep)).To(Succeed())
		dep.Status.ReadyReplicas, dep.Status.Replicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.Objectives).To(Equal([]string{"critical", "batch"}))
		alias := litellm.PoolObjectiveModelName(testDefaultNamespace, name, "critical")
		Expect((*registered)[alias]["extra_headers"]).To(MatchJSON(fmt.Sprintf(`{%q: %q}`, inference.ObjectiveHeader, inference.ObjectiveName(name, "critical"))))
		Expect((*registered)[alias]["api_base"]).To(Equal((*registered)[litellm.PoolModelName(testDefaultNamespace, name)]["api_base"]))

		By("an agent that names an objective calls its model; one naming an objective the pool lacks waits")
		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: testDefaultNamespace, Name: "obj-agent"},
			Spec: platformv1beta1.ManagedAgentSpec{Model: platformv1beta1.ModelSpec{Backend: "VLLM", ModelPoolRef: name, Objective: "critical"}}}
		target, err := resolveModelTarget(ctx, k8sClient, true, ma, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(target.RouterModelName).To(Equal(alias))
		ma.Spec.Model.Objective = "interactive"
		_, err = resolveModelTarget(ctx, k8sClient, true, ma, "")
		Expect(err).To(MatchError(ContainSubstring("declares no routing.objectives entry \"interactive\"")))

		By("dropping an objective deletes its InferenceObjective and deregisters its model")
		pool.Spec.Routing.Objectives = pool.Spec.Routing.Objectives[:1]
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		_, err = objective("batch")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(*registered).NotTo(HaveKey(litellm.PoolObjectiveModelName(testDefaultNamespace, name, "batch")))
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		Expect(pool.Status.Objectives).To(Equal([]string{"critical"}))
	})

	It("runs a disaggregated pool as prefill and decode replicas behind one InferencePool with llm-d's P/D profile, and goes back to one Deployment", func() {
		artifact := newVerifiedArtifact("pd-artifact-" + randSuffix())
		name := "pd-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "Standalone")
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
		pool.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool}
		pool.Spec.Serving.Disaggregation = &platformv1beta1.ModelPoolDisaggregation{PrefillReplicas: 1, DecodeReplicas: 2}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		prefill, decode := &appsv1.Deployment{}, &appsv1.Deployment{}
		prefillKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-prefill"}
		Expect(k8sClient.Get(ctx, prefillKey, prefill)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, decode)).To(Succeed())
		Expect(prefill.Spec.Template.Labels).To(HaveKeyWithValue(vllmstandalone.LabelRole, "prefill"))
		Expect(decode.Spec.Template.Labels).To(HaveKeyWithValue(vllmstandalone.LabelRole, "decode"))
		Expect(*prefill.Spec.Replicas).To(Equal(int32(1)))
		Expect(*decode.Spec.Replicas).To(Equal(int32(2)))
		Expect(decode.Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", defaultPDSidecarImage)))
		ip := &unstructured.Unstructured{}
		ip.SetGroupVersionKind(inference.InferencePoolGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name}, ip)).To(Succeed())
		selector, _, _ := unstructured.NestedStringMap(ip.Object, "spec", "selector", "matchLabels")
		Expect(prefill.Spec.Template.Labels).To(HaveKeyWithValue(platformv1beta1.LabelModelPool, selector[platformv1beta1.LabelModelPool]), "one InferencePool over both roles")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.EPPName(name)}, cm)).To(Succeed())
		Expect(cm.Data["plugins.yaml"]).To(ContainSubstring("disagg-profile-handler"))

		By("ready decode replicas alone do not make the pool Serving: its prefill replicas must be ready too")
		decode.Status.ReadyReplicas, decode.Status.Replicas = 2, 2
		Expect(k8sClient.Status().Update(ctx, decode)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		serving := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		Expect(serving.Status).To(Equal(metav1.ConditionFalse))
		Expect(serving.Message).To(ContainSubstring(name + "-prefill"))

		By("dropping disaggregation removes the prefill replicas and the decode role")
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		pool.Spec.Serving.Disaggregation = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, prefillKey, prefill))).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-standalone"}, decode)).To(Succeed())
		Expect(decode.Spec.Template.Labels).NotTo(HaveKey(vllmstandalone.LabelRole))
		Expect(decode.Spec.Template.Spec.InitContainers).NotTo(ContainElement(HaveField("Name", vllmstandalone.SidecarContainerName)))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.EPPName(name)}, cm)).To(Succeed())
		Expect(cm.Data["plugins.yaml"]).NotTo(ContainSubstring("disagg-profile-handler"))
	})

	It("splits a primary's route with its Serving canary by weight, and the canary also answers to the primary's model name", func() {
		artifact := newVerifiedArtifact("canary-artifact-" + randSuffix())
		primaryName, canaryName := "primary-"+randSuffix(), "canary-"+randSuffix()
		primary := newPool(primaryName, artifact.Name, "Standalone")
		primary.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool}
		canary := newPool(canaryName, artifact.Name, "Standalone")
		canary.Spec.BaseModel = "qwen-0.5b-next"
		canary.Spec.Routing = platformv1beta1.ModelPoolRouting{Mode: platformv1beta1.RoutingModeInferencePool,
			CanaryOf: &platformv1beta1.ModelPoolCanary{ModelPoolRef: primaryName, WeightPercent: 20}}
		for _, p := range []*platformv1beta1.ModelPool{primary, canary} {
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, p) })
		}
		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier,
			GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		reconcileOnce := func(n string) {
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: n}}
			_, _ = r.Reconcile(ctx, req)
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileOnce(canaryName)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: canaryName + "-standalone"}, dep)).To(Succeed())
		args := dep.Spec.Template.Spec.Containers[0].Args
		Expect(args).To(ContainElements("qwen-0.5b-next", "qwen-0.5b"), "the canary serves its own name and its primary's")

		routeBackends := func() []any {
			rt := &unstructured.Unstructured{}
			rt.SetGroupVersionKind(gateway.HTTPRouteGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: inference.RouteName(primaryName)}, rt)).To(Succeed())
			rules, _, _ := unstructured.NestedSlice(rt.Object, "spec", "rules")
			return rules[0].(map[string]any)["backendRefs"].([]any)
		}
		reconcileOnce(primaryName)
		Expect(routeBackends()).To(HaveLen(1), "a canary that is not Serving gets no traffic")

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: canaryName}, canary)).To(Succeed())
		apimeta.SetStatusCondition(&canary.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionServing, Status: metav1.ConditionTrue, Reason: "DeploymentReady"})
		Expect(k8sClient.Status().Update(ctx, canary)).To(Succeed())
		reconcileOnce(primaryName)
		backends := routeBackends()
		Expect(backends).To(HaveLen(2))
		Expect(backends[0]).To(HaveKeyWithValue("weight", int64(80)))
		Expect(backends[1]).To(And(HaveKeyWithValue("name", canaryName), HaveKeyWithValue("weight", int64(20))))
		Expect(primaryOfCanary()(ctx, canary)).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: primaryName}}))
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
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown), "KubeRay isn't running in envtest, so no status.conditions ever appear")
		Expect(cond.Reason).To(Equal("RayServiceStatusUnknown"))
	})

	It("gives a Ray cluster that runs already the pool's present limits", func() {
		artifact := newVerifiedArtifact("raylimits-artifact-" + randSuffix())
		name := "raylimits-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "RayService")
		pool.Spec.Autoscaling.MinReplicas, pool.Spec.Autoscaling.MaxReplicas = 1, 3
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		// As KubeRay makes it, here from a pool of other limits, with a worker Ray's autoscaler added.
		cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"headGroupSpec": map[string]any{"rayStartParams": map[string]any{}, "template": map[string]any{
				"spec": map[string]any{"containers": []any{map[string]any{"name": "ray-head", "image": "ray"}}}}},
			"workerGroupSpecs": []any{map[string]any{
				"groupName": "worker", "replicas": int64(2), "minReplicas": int64(0), "maxReplicas": int64(2), "rayStartParams": map[string]any{},
				"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "ray-worker", "image": "ray"}}}}}},
		}}}
		cluster.SetGroupVersionKind(ray.RayClusterGVK)
		cluster.SetNamespace(testDefaultNamespace)
		cluster.SetName(name + "-abcde")
		cluster.SetLabels(map[string]string{"ray.io/originated-from-crd": "RayService", "ray.io/originated-from-cr-name": name})
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cluster) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		limits := func(minReplicas, maxReplicas int32, scaleToZero bool) []int64 {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
			pool.Spec.Autoscaling.MinReplicas, pool.Spec.Autoscaling.MaxReplicas, pool.Spec.ScaleToZero = minReplicas, maxReplicas, &scaleToZero
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			groups, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "workerGroupSpecs")
			g := groups[0].(map[string]any)
			return []int64{g["minReplicas"].(int64), g["replicas"].(int64), g["maxReplicas"].(int64)}
		}
		Expect(limits(1, 3, true)).To(Equal([]int64{1, 2, 3}), "the autoscaler's worker stays")
		Expect(limits(0, 3, true)).To(Equal([]int64{0, 2, 3}), "the autoscaler may now take every worker away")
		Expect(limits(3, 4, true)).To(Equal([]int64{3, 3, 4}), "never fewer workers than the floor")
		Expect(limits(1, 4, false)).To(Equal([]int64{1, 1, 4}), "without the autoscaler, the floor is the count")
	})

	It("lets KubeRay reach a RayService pool, and its autoscaler the API server", func() {
		artifact := newVerifiedArtifact("raynet-artifact-" + randSuffix())
		name := "raynet-pool-" + randSuffix()
		pool := newPool(name, artifact.Name, "RayService")
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		r := &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: applier, KubeRayNamespace: "ray-operators", EfficiencyEnabled: true,
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req) // finalizer
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		var np networkingv1.NetworkPolicy
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: netpolicy.ModelPoolPolicyName(name)}, &np)).To(Succeed())
		openTo := func(namespace string) (ports []int32) {
			for _, rule := range np.Spec.Ingress {
				for _, from := range rule.From {
					if from.NamespaceSelector != nil && from.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == namespace {
						for _, p := range rule.Ports {
							ports = append(ports, p.Port.IntVal)
						}
					}
				}
			}
			return ports
		}
		Expect(openTo("ray-operators")).To(ConsistOf(int32(8000), int32(8265)))
		Expect(openTo(defaultPrometheusNamespace)).To(ConsistOf(int32(8080)), "a scrape of the Serve port is a request, which wakes an idle pool")

		apiServer := types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-ray-apiserver"}
		var egress networkingv1.NetworkPolicy
		Expect(k8sClient.Get(ctx, apiServer, &egress)).To(Succeed())
		Expect(egress.Spec.PodSelector.MatchLabels).To(Equal(map[string]string{
			platformv1beta1.LabelModelPool: name, "ray.io/node-type": "head"}), "only the head runs the autoscaler")
		Expect(egress.Spec.Egress[0].To[0].IPBlock.CIDR).To(Equal("172.18.0.2/32"))

		By("closing it again when the pool runs without Ray's autoscaler")
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed())
		pool.Spec.ScaleToZero = ptr.To(false)
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, apiServer, &egress))).To(BeTrue())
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

		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "consumer-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessEchoImage},
				Model: platformv1beta1.ModelSpec{
					Backend: platformv1beta1.ModelBackendVLLM, ModelPoolRef: name,
					Hardware: &platformv1beta1.HardwareSpec{Accelerator: "none"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(Succeed(), "PoolInUse must keep the finalizer, not let the object be removed")
		cond := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		Expect(cond.Reason).To(Equal("PoolInUse"))

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, pool)).To(HaveOccurred(), "the pool should be gone once no ManagedAgent references it")
	})
})

// fakeLiteLLMModelServer is LiteLLM's model-management API as verified live against v1.97.0
// (see pkg/litellm/model.go): the registry it keeps is returned keyed by model id, with each
// entry's litellm_params.
func fakeLiteLLMModelServer() (*httptest.Server, *map[string]map[string]string) {
	registry := map[string]map[string]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("/model/info", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("litellm_model_id")
		params, ok := registry[id]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":{"error":"Model id = ` + id + ` not found on litellm proxy"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
			"model_name": id, "litellm_params": params, "model_info": map[string]any{"id": id}}}})
	})
	upsert := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params map[string]any `json:"litellm_params"`
			Info   map[string]any `json:"model_info"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// Every param as a string; an object (extra_headers) as its JSON.
		params := map[string]string{}
		for k, v := range req.Params {
			if s, ok := v.(string); ok {
				params[k] = s
				continue
			}
			raw, _ := json.Marshal(v)
			params[k] = string(raw)
		}
		registry[req.Info["id"].(string)] = params
		_, _ = w.Write([]byte(`{}`))
	}
	mux.HandleFunc("/model/new", upsert)
	mux.HandleFunc("/model/update", upsert)
	mux.HandleFunc("/model/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, ok := registry[req.ID]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Model with id=` + req.ID + ` not found in db"}}`))
			return
		}
		delete(registry, req.ID)
		_, _ = w.Write([]byte(`{"message":"deleted"}`))
	})
	return httptest.NewServer(mux), &registry
}
