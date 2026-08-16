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

var _ = Describe("ModelPool Webhook", func() {
	newPool := func(name, quantization string) *platformv1alpha1.ModelPool {
		return &platformv1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: platformv1alpha1.ModelPoolSpec{
				BaseModel:    "qwen3-8b-instruct",
				ArtifactRef:  "qwen3-8b-instruct",
				Quantization: quantization,
			},
		}
	}

	Context("quantization validation", func() {
		It("denies gguf: no current serving mode supports it", func() {
			pool := newPool(uniqueName("pool-gguf"), "gguf")
			err := k8sClient.Create(ctx, pool)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("gguf"))
		})

		It("allows fp8", func() {
			pool := newPool(uniqueName("pool-fp8"), "fp8")
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		})

		It("allows the unset (none) default", func() {
			pool := newPool(uniqueName("pool-none"), "")
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		})
	})
})
