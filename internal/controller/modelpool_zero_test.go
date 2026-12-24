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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/netpolicy"
)

var _ = Describe("ModelPoolReconciler scaling a Standalone pool to zero", func() {
	var (
		pool       *platformv1beta1.ModelPool
		r          *ModelPoolReconciler
		registered *map[string]map[string]string
		key        client.ObjectKey // of the pool
		engine     client.ObjectKey // of what the engine runs as
	)

	BeforeEach(func(ctx SpecContext) {
		suffix := randSuffix()
		artifact := &platformv1beta1.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "zero-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{Format: testArtifactFormat,
				Source: platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B-Instruct"}}}
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, artifact) })
		for _, c := range []string{platformv1beta1.ConditionVerified, platformv1beta1.ConditionLicenseApproved} {
			apimeta.SetStatusCondition(&artifact.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue, Reason: "Test"})
		}
		Expect(k8sClient.Status().Update(ctx, artifact)).To(Succeed())
		pool = &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "zero-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: artifact.Name,
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MaxReplicas: 1, TargetQueueDepth: 3},
				Serving:     platformv1beta1.ModelPoolServing{Mode: servingModeStandalone}}}
		key = client.ObjectKeyFromObject(pool)
		engine = client.ObjectKey{Namespace: key.Namespace, Name: key.Name + "-standalone"}
		router, models := fakeLiteLLMModelServer()
		DeferCleanup(router.Close)
		registered = models
		r = &ModelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: &Applier{Client: k8sClient, Scheme: k8sClient.Scheme()},
			LiteLLM: litellm.NewClient(router.URL, "sk-test", nil), KEDAHTTPNamespace: "keda"}
	})

	create := func(ctx context.Context) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			if k8sClient.Get(ctx, key, pool) == nil {
				pool.Finalizers = nil
				_ = k8sClient.Update(ctx, pool)
				_ = k8sClient.Delete(ctx, pool)
			}
		})
	}
	reconciled := func(ctx context.Context) reconcile.Result {
		GinkgoHelper()
		var res reconcile.Result
		for range 2 {
			var err error
			res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		return res
	}
	get := func(ctx context.Context, gvk schema.GroupVersionKind) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		return u, k8sClient.Get(ctx, engine, u)
	}
	// deployed sets the engine's Deployment to what KEDA and the kubelets would make of it.
	deployed := func(ctx context.Context, replicas, ready int32, unavailableFor time.Duration) *appsv1.Deployment {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, engine, dep)).To(Succeed())
		dep.Spec.Replicas = ptr.To(replicas)
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = replicas, ready
		available := corev1.ConditionTrue
		if unavailableFor > 0 {
			available = corev1.ConditionFalse
		}
		dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: available, Reason: "Test",
			LastTransitionTime: metav1.NewTime(time.Now().Add(-unavailableFor))}}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		return dep
	}
	accept := func(ctx context.Context) {
		GinkgoHelper()
		route, err := get(ctx, interceptorRouteGVK)
		Expect(err).NotTo(HaveOccurred())
		Expect(unstructured.SetNestedSlice(route.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "Reconciled",
			"message": "", "lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339)}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
	}
	upstream := func() string { return (*registered)[litellm.PoolModelName(key.Namespace, key.Name)]["api_base"] }
	const interceptor = "http://keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local:8080/v1"

	It("lets KEDA stop the pool only once the router calls it through the interceptor, and stays Serving while it sleeps and wakes", func(ctx SpecContext) {
		create(ctx)
		reconciled(ctx)
		_, err := get(ctx, scaledObjectGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the pool has not served yet")
		route, err := get(ctx, interceptorRouteGVK)
		Expect(err).NotTo(HaveOccurred())
		spec := route.Object["spec"].(map[string]any)
		Expect(spec["target"]).To(And(HaveKeyWithValue("service", engine.Name), HaveKeyWithValue("port", BeNumerically("==", 8000))))
		Expect(spec["rules"]).To(ConsistOf(HaveKeyWithValue("headers", ConsistOf(And(
			HaveKeyWithValue("name", "X-Agentidp-Pool"), HaveKeyWithValue("value", key.Namespace+"."+key.Name))))))
		Expect(spec["scalingMetric"]).To(HaveKeyWithValue("concurrency", HaveKeyWithValue("targetValue", BeNumerically("==", 3))))
		Expect(spec["timeouts"]).To(HaveKeyWithValue("responseHeader", "0s"), "a long answer that is not streamed sends its headers last")

		By("serving on its Service until the add-on has the route")
		deployed(ctx, 1, 1, 0)
		reconciled(ctx)
		Expect(upstream()).To(Equal(pool.Status.ServingEndpoint))
		_, err = get(ctx, scaledObjectGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		accept(ctx)
		res := reconciled(ctx)
		Expect(upstream()).To(Equal(interceptor))
		Expect((*registered)[litellm.PoolModelName(key.Namespace, key.Name)]["extra_headers"]).To(MatchJSON(`{"X-Agentidp-Pool":"` + key.Namespace + `.` + key.Name + `"}`))
		Expect(res.RequeueAfter).To(Equal(modelPoolRequeueInterval), "nothing else tells of a pool that went to sleep")
		so, err := get(ctx, scaledObjectGVK)
		Expect(err).NotTo(HaveOccurred())
		Expect(so.Object["spec"]).To(And(HaveKeyWithValue("minReplicaCount", BeNumerically("==", 0)), HaveKeyWithValue("maxReplicaCount", BeNumerically("==", 1)),
			HaveKeyWithValue("triggers", ConsistOf(And(HaveKeyWithValue("type", "external-push"), HaveKeyWithValue("metadata", And(
				HaveKeyWithValue("interceptorRoute", engine.Name),
				HaveKeyWithValue("scalerAddress", "keda-add-ons-http-external-scaler.keda.svc.cluster.local:9090"))))))))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: netpolicy.ModelPoolPolicyName(key.Name)}, np)).To(Succeed())
		Expect(np.Spec.Ingress).To(ContainElement(HaveField("From", ConsistOf(HaveField("NamespaceSelector.MatchLabels", HaveKeyWithValue("kubernetes.io/metadata.name", "keda"))))))

		serving := func() *metav1.Condition {
			return apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing)
		}
		since := serving().LastTransitionTime
		By("sleeping")
		deployed(ctx, 0, 0, 0)
		reconciled(ctx)
		Expect(*serving()).To(And(HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "ScaledToZero"), HaveField("LastTransitionTime", since)))
		Expect(pool.Status.Replicas).To(BeZero())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, engine, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(BeZero(), "the count is KEDA's")
		By("waking")
		deployed(ctx, 1, 0, time.Minute)
		reconciled(ctx)
		Expect(*serving()).To(And(HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "Waking")))
		By("not waking")
		deployed(ctx, 1, 0, 11*time.Minute)
		reconciled(ctx)
		Expect(*serving()).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", "DeploymentNotReady")))
		Expect(upstream()).To(Equal(interceptor))

		By("keeping a replica again, which the router calls once it serves")
		deployed(ctx, 0, 0, 0)
		pool.Spec.ScaleToZero = ptr.To(false)
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconciled(ctx)
		Expect(k8sClient.Get(ctx, engine, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
		_, err = get(ctx, scaledObjectGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(upstream()).To(Equal(interceptor))
		_, err = get(ctx, interceptorRouteGVK)
		Expect(err).NotTo(HaveOccurred(), "the router still calls through it")
		deployed(ctx, 1, 1, 0)
		reconciled(ctx)
		Expect(upstream()).To(Equal(pool.Status.ServingEndpoint))
		_, err = get(ctx, interceptorRouteGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(apimeta.FindStatusCondition(pool.Status.Conditions, conditionScaleToZeroRouted)).To(BeNil())
	})

	It("keeps the pool's own metric beside the requests", func(ctx SpecContext) {
		pool.Spec.Autoscaling.MaxReplicas = 3
		create(ctx)
		reconciled(ctx)
		deployed(ctx, 1, 1, 0)
		accept(ctx)
		reconciled(ctx)
		triggers := func() []any {
			GinkgoHelper()
			so, err := get(ctx, scaledObjectGVK)
			Expect(err).NotTo(HaveOccurred())
			got, _, _ := unstructured.NestedSlice(so.Object, "spec", "triggers")
			return got
		}
		Expect(triggers()).To(ConsistOf(HaveKeyWithValue("type", "external-push"),
			And(HaveKeyWithValue("type", "cpu"), HaveKeyWithValue("metricType", "Utilization"), HaveKeyWithValue("metadata", HaveKeyWithValue("value", "80")))))
		pool.Spec.Autoscaling.Metric = platformv1beta1.AutoscalingMetricQueueDepth
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		reconciled(ctx)
		Expect(triggers()).To(ConsistOf(HaveKeyWithValue("type", "external-push"), HaveKeyWithValue("type", "prometheus")))
	})

	DescribeTable("leaves a pool running", func(ctx SpecContext, change func()) {
		change()
		create(ctx)
		reconciled(ctx)
		deployed(ctx, 1, 1, 0)
		reconciled(ctx)
		_, err := get(ctx, interceptorRouteGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		_, err = get(ctx, scaledObjectGVK)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	},
		Entry("without the add-on", func() { r.KEDAHTTPNamespace = "" }),
		Entry("without the model router", func() { r.LiteLLM = nil }),
		Entry("with a floor", func() { pool.Spec.Autoscaling.MinReplicas = 1 }),
		Entry("with scaleToZero false", func() { pool.Spec.ScaleToZero = ptr.To(false) }),
		Entry("behind an endpoint picker", func() { pool.Spec.Routing.Mode = platformv1beta1.RoutingModeInferencePool }),
	)
})
