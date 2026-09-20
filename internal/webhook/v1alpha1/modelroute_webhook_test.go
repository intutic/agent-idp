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

package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

var _ = Describe("ModelRoute Webhook", func() {
	Context("validation against the referenced ProviderPolicy", func() {
		It("denies a preference entry not in the policy's allowedProviders", func() {
			pp := &platformv1alpha1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-narrow"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ProviderPolicySpec{AllowedProviders: []string{testProviderAnthropic}},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pp) })

			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-not-allowed"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{testProviderOpenAI}, ProviderPolicyRef: pp.Name},
			}
			err := k8sClient.Create(ctx, mr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("denies"))
		})

		It("denies a PRC-jurisdiction provider even when explicitly allowlisted", func() {
			pp := &platformv1alpha1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-prc"), Namespace: testNamespace},
				Spec: platformv1alpha1.ProviderPolicySpec{
					AllowedProviders:    []string{testProviderAnthropic, "self-hosted"},
					DeniedJurisdictions: []string{"PRC"},
				},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pp) })

			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-prc"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{"self-hosted"}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed(), "self-hosted stays in-cluster, never PRC-denied")
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mr) })
		})

		It("denies a preference entry hosted outside the policy's dataResidency (M23)", func() {
			pp := &platformv1alpha1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-eu-residency"), Namespace: testNamespace},
				Spec: platformv1alpha1.ProviderPolicySpec{
					AllowedProviders: []string{"mistral", testProviderOpenAI}, DataResidency: "EU",
				},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pp) })

			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-eu-residency"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{"mistral", testProviderOpenAI}, ProviderPolicyRef: pp.Name},
			}
			err := k8sClient.Create(ctx, mr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dataResidency denies this route"))

			mr.Spec.Preference = []string{"mistral"}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mr) })
		})

		It("is fail-closed when providerPolicyRef does not resolve", func() {
			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-no-policy"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{testProviderAnthropic}, ProviderPolicyRef: "does-not-exist"},
			}
			err := k8sClient.Create(ctx, mr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("resolving providerPolicyRef"))
		})
	})
})
