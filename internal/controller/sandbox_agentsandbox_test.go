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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/sandbox"
)

const testWarmPoolName = "pool-standard"

func newSandboxTestAgent(name string) *platformv1alpha1.ManagedAgent {
	return &platformv1alpha1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
		Spec: platformv1alpha1.ManagedAgentSpec{
			Harness: platformv1alpha1.HarnessSpec{
				Type:  platformv1alpha1.HarnessTypeCustom,
				Image: testHarnessEchoImage,
			},
			Model: platformv1alpha1.ModelSpec{
				Backend:  platformv1alpha1.ModelBackendExternalAPI,
				Provider: testProviderAnthropic,
				Model:    testModelName,
			},
		},
	}
}

// simulateSandboxAdoption stands in for agent-sandbox's own controller (which doesn't run
// under envtest): creates a Sandbox object and marks the claim Ready + adopted, the same
// shape a real bind/cold-create would leave behind.
func simulateSandboxAdoption(claim *unstructured.Unstructured, serviceFQDN string) {
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(sandbox.SandboxGVK)
	sb.SetName(claim.GetName() + "-abc123")
	sb.SetNamespace(claim.GetNamespace())
	Expect(unstructured.SetNestedMap(sb.Object, map[string]any{
		"podTemplate": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "harness", "image": testHarnessEchoImage}},
		}},
	}, "spec")).To(Succeed())
	Expect(k8sClient.Create(ctx, sb)).To(Succeed())
	if serviceFQDN != "" {
		Expect(unstructured.SetNestedField(sb.Object, serviceFQDN, "status", "serviceFQDN")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
	}
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, sb) })

	Expect(unstructured.SetNestedField(claim.Object, sb.GetName(), "status", "sandbox", "name")).To(Succeed())
	setUnstructuredCondition(claim, "Ready")
}

var _ = Describe("SandboxReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	It("reports NotRequested when sandbox.enabled is false", func() {
		ma := newSandboxTestAgent("sandbox-disabled-" + randSuffix())
		r := &SandboxReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxDisabled"))
	})

	It("claims against a named shared pool, bootstraps TTL once, and resolves the endpoint once ready", func() {
		ma := newSandboxTestAgent("sandbox-shared-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true, WarmPool: testWarmPoolName, TTLSeconds: 60}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SandboxClaimNotReady"))
		Expect(ma.Status.SandboxTTLDeadline).NotTo(BeNil(), "TTL should bootstrap on first reconcile even before the claim is ready")
		firstDeadline := ma.Status.SandboxTTLDeadline.DeepCopy()

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, live)).To(Succeed())
		warmPoolRef, _, _ := unstructured.NestedString(live.Object, "spec", "warmPoolRef", "name")
		Expect(warmPoolRef).To(Equal(testWarmPoolName))

		By("reconciling again and confirming the TTL deadline does not reset forward")
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		// The stored value round-trips through an RFC3339 (second-precision) string, so
		// compare within a second rather than requiring bit-for-bit equality — the point of
		// this assertion is that reconcileTTL did NOT re-bootstrap a fresh "now + ttl"
		// value, which would differ by ~ttlSeconds, not a fraction of a second.
		Expect(ma.Status.SandboxTTLDeadline.Time).To(BeTemporally("~", firstDeadline.Time, time.Second))

		By("simulating agent-sandbox adopting a Sandbox and marking the claim Ready")
		simulateSandboxAdoption(live, "sandbox-shared.default.svc.cluster.local")

		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(ma.Status.Endpoint).To(Equal("http://sandbox-shared.default.svc.cluster.local:8080/v1/tasks"))

		By("tearing down deletes only the claim, never the shared pool")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), live)).NotTo(Succeed())
	})

	It("auto-creates a per-agent template and pool when warmPool is empty", func() {
		ma := newSandboxTestAgent("sandbox-auto-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true, Runtime: "gvisor"}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{Client: k8sClient, Applier: applier}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
		Expect(containers).To(HaveLen(1))
		Expect(containers[0].(map[string]any)["image"]).To(Equal(ma.Spec.Harness.Image))

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)).To(Succeed())
		replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
		Expect(replicas).To(BeEquivalentTo(0))

		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, claim)).To(Succeed())
		warmPoolRef, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
		Expect(warmPoolRef).To(Equal(sandbox.WarmPoolName(ma)))

		By("tearing down deletes the claim, pool, and template")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)).NotTo(Succeed())
	})

	It("errors when warmPool is empty and no harness image is set", func() {
		ma := newSandboxTestAgent("sandbox-noimage-" + randSuffix())
		ma.Spec.Harness.Image = ""
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}

		r := &SandboxReconciler{Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("NetworkReconciler", func() {
	r := NetworkReconciler{}

	It("reports NotImplemented for a non-sandboxed agent", func() {
		ma := newSandboxTestAgent("network-nonsandboxed-" + randSuffix())
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("NonSandboxedNetworkPolicyNotImplemented"))
	})

	It("reports Reconciled for a sandboxed agent (the policy is embedded in its SandboxTemplate)", func() {
		ma := newSandboxTestAgent("network-sandboxed-" + randSuffix())
		ma.Spec.Sandbox.Enabled = true
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("EmbeddedInSandboxTemplate"))
	})
})

var _ = Describe("SandboxGCSweeper", func() {
	It("deletes an auto-created pool whose ManagedAgent switched to a named shared pool", func() {
		ma := newSandboxTestAgent("gc-switched-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		applier := NewApplier(k8sClient, k8sClient.Scheme())
		r := &SandboxReconciler{Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())

		By("switching the agent to a named shared pool, making the auto-created one stale")
		ma.Spec.Sandbox.WarmPool = testWarmPoolName
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())

		sweeper := &SandboxGCSweeper{Client: k8sClient}
		sweeper.sweep(ctx)

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)
		}).ShouldNot(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)
		}).ShouldNot(Succeed())
	})

	It("leaves an auto-created pool alone while its agent still needs it", func() {
		ma := newSandboxTestAgent("gc-live-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		applier := NewApplier(k8sClient, k8sClient.Scheme())
		r := &SandboxReconciler{Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		sweeper := &SandboxGCSweeper{Client: k8sClient}
		sweeper.sweep(ctx)

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Consistently(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)
		}, 2*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})
