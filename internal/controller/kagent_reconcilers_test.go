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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// These specs exercise KagentModelReconciler/KagentHarnessReconciler against the real
// kagent.dev CRDs vendored in test/crds/external (no live kagent controller runs under
// envtest, so "ready" is simulated by patching status.conditions directly, the same way a
// real kagent reconciler would).

func newKagentTestAgent(name string) *platformv1alpha1.ManagedAgent {
	return &platformv1alpha1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
		Spec: platformv1alpha1.ManagedAgentSpec{
			Harness: platformv1alpha1.HarnessSpec{
				Type:          platformv1alpha1.HarnessTypeDeclarative,
				SystemMessage: "You are a helpful assistant.",
			},
			Model: platformv1alpha1.ModelSpec{
				Backend:      platformv1alpha1.ModelBackendExternalAPI,
				Provider:     testProviderAnthropic,
				Model:        testModelName,
				APIKeySecret: "dummy-key",
			},
		},
	}
}

func setUnstructuredCondition(u *unstructured.Unstructured, condType string) {
	conditions := []any{
		map[string]any{
			"type":               condType,
			"status":             string(metav1.ConditionTrue),
			"reason":             "Test",
			"message":            "set by test",
			"lastTransitionTime": metav1.Now().Format("2006-01-02T15:04:05Z"),
		},
	}
	Expect(unstructured.SetNestedSlice(u.Object, conditions, "status", "conditions")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
}

var _ = Describe("KagentModelReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	It("reports NotImplemented for a non-ExternalAPI backend", func() {
		ma := newKagentTestAgent("model-notimpl-" + randSuffix())
		ma.Spec.Model.Backend = platformv1alpha1.ModelBackendVLLM
		r := &KagentModelReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("BackendNotImplemented"))
	})

	It("applies a ModelConfig and reports not-ready until kagent sets Accepted=True", func() {
		ma := newKagentTestAgent("model-ready-" + randSuffix())
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentModelReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ModelConfigNotAccepted"))

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.ModelConfigGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		provider, _, _ := unstructured.NestedString(live.Object, "spec", "provider")
		Expect(provider).To(Equal("Anthropic"))

		By("simulating kagent's controller setting Accepted=True")
		setUnstructuredCondition(live, "Accepted")

		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("ModelConfigAccepted"))

		By("tearing down deletes the ModelConfig")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), live)).NotTo(Succeed())
	})
})

var _ = Describe("KagentHarnessReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	It("reports NotImplemented for a catalog harness type", func() {
		ma := newKagentTestAgent("harness-notimpl-" + randSuffix())
		ma.Spec.Harness.Type = "OpenHands"
		r := &KagentHarnessReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("HarnessCatalogNotImplemented"))
	})

	It("defers to the sandbox sub-reconciler entirely when sandbox.enabled is true", func() {
		ma := newKagentTestAgent("harness-sandboxed-" + randSuffix())
		ma.Spec.Harness.Type = platformv1alpha1.HarnessTypeCustom
		ma.Spec.Harness.Image = testHarnessEchoImage
		ma.Spec.Sandbox.Enabled = true
		r := &KagentHarnessReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxOwnsHarness"))

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.AgentGVK)
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.AgentName(ma)}, live)
		Expect(err).To(HaveOccurred(), "no kagent Agent should be created for a sandboxed harness")
	})

	It("applies a Declarative Agent, sets the endpoint, and reports not-ready until kagent sets Ready", func() {
		ma := newKagentTestAgent("harness-ready-" + randSuffix())
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentHarnessReconciler{Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("AgentNotReady"))
		Expect(ma.Status.Endpoint).To(Equal(fmt.Sprintf(
			"http://kagent-controller.kagent.svc.cluster.local:8083/api/a2a/%s/%s", ma.Namespace, kagent.AgentName(ma))))

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.AgentGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.AgentName(ma)}, live)).To(Succeed())

		By("simulating kagent's controller setting Ready=True")
		setUnstructuredCondition(live, "Ready")

		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("AgentReady"))

		By("tearing down deletes the Agent")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), live)).NotTo(Succeed())
	})
})
