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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
	"k8s.io/utils/ptr"
)

var _ = Describe("GatewayExtProcResolver", func() {
	var r *GatewayExtProcResolver

	BeforeEach(func() {
		r = &GatewayExtProcResolver{Client: k8sClient}
	})

	It("reports ok=false, no error, for a ManagedAgent that doesn't exist", func() {
		_, _, ok, err := r.Resolve(ctx, testDefaultNamespace, "does-not-exist-"+randSuffix())
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("reports ok=false when guardrails are disabled", func() {
		ma := newTestManagedAgent("extproc-disabled-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{DLP: guardrailDisabledValue, PromptInjection: guardrailDisabledValue}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		_, _, ok, err := r.Resolve(ctx, ma.Namespace, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("reports ok=false when the referenced GuardrailPolicy doesn't exist", func() {
		ma := newTestManagedAgent("extproc-nopolicy-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: "does-not-exist-" + randSuffix(), DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		_, _, ok, err := r.Resolve(ctx, ma.Namespace, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("reports ok=false when the resolved provider isn't registered", func() {
		policyName := "extproc-unregistered-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.GuardrailPolicySpec{Provider: "nemo", DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestManagedAgent("extproc-unregisteredprovider-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		_, _, ok, err := r.Resolve(ctx, ma.Namespace, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("resolves a real provider and mapped config for a fully-configured agent", func() {
		policyName := "extproc-resolved-" + randSuffix()
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.GuardrailPolicySpec{Provider: "intutic", DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: "block"}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestManagedAgent("extproc-resolved-" + randSuffix())
		ma.Spec.Guardrails = platformv1alpha1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		provider, cfg, ok, err := r.Resolve(ctx, ma.Namespace, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(provider.Name()).To(Equal("intutic"))
		Expect(cfg.Raw).NotTo(BeEmpty())
	})
})
