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

var _ = Describe("TelemetryPolicy Webhook", func() {
	newPolicy := func(name string, isDefault bool) *platformv1alpha1.TelemetryPolicy {
		return &platformv1alpha1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       platformv1alpha1.TelemetryPolicySpec{Default: isDefault},
		}
	}

	Context("at most one default per namespace", func() {
		It("allows the first default policy in a namespace", func() {
			tp := newPolicy(uniqueName("tp-first-default"), true)
			Expect(k8sClient.Create(ctx, tp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })
		})

		It("denies a second default policy while the first still exists", func() {
			first := newPolicy(uniqueName("tp-existing-default"), true)
			Expect(k8sClient.Create(ctx, first)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, first) })

			second := newPolicy(uniqueName("tp-conflicting-default"), true)
			err := k8sClient.Create(ctx, second)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already has a default TelemetryPolicy"))
		})

		It("allows any number of non-default policies", func() {
			a := newPolicy(uniqueName("tp-nondefault-a"), false)
			Expect(k8sClient.Create(ctx, a)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, a) })

			b := newPolicy(uniqueName("tp-nondefault-b"), false)
			Expect(k8sClient.Create(ctx, b)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, b) })
		})

		It("allows updating an already-default policy without self-conflicting", func() {
			tp := newPolicy(uniqueName("tp-self-update"), true)
			Expect(k8sClient.Create(ctx, tp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

			tp.Spec.SamplingPercent = int32Ptr(42)
			Expect(k8sClient.Update(ctx, tp)).To(Succeed())
		})

		It("allows a second default once the first is deleted", func() {
			first := newPolicy(uniqueName("tp-deleted-default"), true)
			Expect(k8sClient.Create(ctx, first)).To(Succeed())
			Expect(k8sClient.Delete(ctx, first)).To(Succeed())

			second := newPolicy(uniqueName("tp-replacement-default"), true)
			Expect(k8sClient.Create(ctx, second)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, second) })
		})
	})
})

func int32Ptr(v int32) *int32 { return &v }
