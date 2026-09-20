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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
	"k8s.io/utils/ptr"
)

const testGuardrailPolicyName = "default-guardrails"

// testGuardrailsRequestedDLP is a non-"none" GuardrailSpec.DLP value. Tests below construct
// ManagedAgent objects as plain Go structs rather than via k8sClient.Create, so they bypass
// the CRD structural-schema default (DLP defaults to "intutic") and must set it explicitly
// to exercise the "guardrails requested" path.
const testGuardrailsRequestedDLP = "intutic"

var _ = Describe("GuardrailReconciler", func() {
	var r *GuardrailReconciler

	BeforeEach(func() {
		r = &GuardrailReconciler{Client: k8sClient}
	})

	newTestAgent := func(name string) *platformv1alpha1.ManagedAgent {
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

	It("reports NotRequested when both DLP and prompt-injection are disabled", func() {
		ma := newTestAgent("guardrail-disabled-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{DLP: guardrailDisabledValue, PromptInjection: guardrailDisabledValue}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("GuardrailsDisabled"))
	})

	It("reports NotImplemented for the kagent-routed path (sandbox disabled)", func() {
		ma := newTestAgent("guardrail-kagent-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: testGuardrailPolicyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionUnknown))
		Expect(outcome.Reason).To(Equal("KagentRoutedGuardrailNotImplemented"))
	})

	It("reports NotImplemented for a sandboxed agent claiming from a shared warm pool", func() {
		ma := newTestAgent("guardrail-sharedpool-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true, WarmPool: testWarmPoolName}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: testGuardrailPolicyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionUnknown))
		Expect(outcome.Reason).To(Equal("SharedWarmPoolGuardrailNotImplemented"))
	})

	It("reports False when the referenced GuardrailPolicy doesn't exist", func() {
		ma := newTestAgent("guardrail-notfound-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: "does-not-exist-" + randSuffix(), DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("PolicyNotFound"))
	})

	It("reports False/ProviderNotRegistered when the policy names an unregistered provider", func() {
		policyName := "unregistered-provider-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.GuardrailPolicySpec{Provider: "nemo", DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-unregistered-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ProviderNotRegistered"))
	})

	It("reports False/UnsupportedField when dlp.pii is requested against the intutic provider", func() {
		policyName := "pii-unsupported-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.GuardrailPolicySpec{
				Provider: "intutic",
				DLP:      platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), PII: true},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-pii-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("UnsupportedField"))
		Expect(outcome.Message).To(ContainSubstring("dlp.pii"))
	})

	It("reports False/UnsupportedField when promptInjection is requested against the intutic provider", func() {
		policyName := "promptinjection-unsupported-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.GuardrailPolicySpec{
				Provider:        "intutic",
				DLP:             platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)},
				PromptInjection: platformv1alpha1.GuardrailPromptInjectionSpec{Enabled: true},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-promptinjection-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("UnsupportedField"))
		Expect(outcome.Message).To(ContainSubstring("promptInjection"))
	})

	It("reports False/UnsupportedField when an egress allowlist is requested (no live enforcement path yet)", func() {
		policyName := "egress-unsupported-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.GuardrailPolicySpec{
				DLP:    platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)},
				Egress: platformv1alpha1.GuardrailEgressSpec{Allow: []string{"api.example.com"}},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-egress-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("UnsupportedField"))
		Expect(outcome.Message).To(ContainSubstring("egress"))
	})

	It("reports Reconciled when the sandboxed agent uses the auto-pool path and the policy resolves", func() {
		policyName := "default-guardrails-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-resolved-" + randSuffix())
		ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("PolicyResolved"))
	})
})
