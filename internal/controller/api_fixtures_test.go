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
	"os"
	"path/filepath"
	"regexp"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
)

// This file exercises the CEL/required/enum validation markers declared across the
// api/v1alpha1 types against a real envtest API server — the only authoritative check for
// CEL compile/cost errors (see the implementation plan's top risk on the ProviderPolicy
// PRC-distinction rule). It also asserts structural (CRD-level) defaulting and the
// ManagedAgent scale subresource.

func mustRead(path string) []byte {
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred(), "reading %s", path)
	return data
}

func loadFixture(path string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	Expect(yaml.Unmarshal(mustRead(path), &obj.Object)).To(Succeed(), "parsing fixture %s", path)
	return obj
}

func fixturePaths(dir string) []string {
	full := filepath.Join("..", "..", "test", "fixtures", dir)
	entries, err := os.ReadDir(full)
	Expect(err).NotTo(HaveOccurred(), "reading fixture dir %s", full)
	var paths []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".yaml" {
			paths = append(paths, filepath.Join(full, e.Name()))
		}
	}
	Expect(paths).NotTo(BeEmpty(), "no fixtures found in %s", full)
	return paths
}

var _ = Describe("CRD validation fixtures", func() {
	Context("valid fixtures", func() {
		for _, p := range fixturePaths("valid") {
			It("is accepted: "+filepath.Base(p), func() {
				obj := loadFixture(p)
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			})
		}
	})

	Context("invalid fixtures", func() {
		for _, p := range fixturePaths("invalid") {
			It("is rejected: "+filepath.Base(p), func() {
				obj := loadFixture(p)
				err := k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid admission error, got: %v", err)
			})
		}
	})
})

var _ = Describe("ManagedAgent structural defaults", func() {
	It("applies CRD-level defaults on create", func() {
		ma := &platformv1alpha1.ManagedAgent{}
		Expect(yaml.Unmarshal(mustRead("../../test/fixtures/valid/managedagent-externalapi.yaml"), ma)).To(Succeed())
		ma.Name = "fixture-defaults-roundtrip"

		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ma)).To(Succeed()) })

		got := &platformv1alpha1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())

		Expect(got.Spec.Replicas).NotTo(BeNil())
		Expect(*got.Spec.Replicas).To(Equal(int32(1)))
		Expect(got.Spec.Sandbox.Runtime).To(Equal("gvisor"))
		Expect(got.Spec.Guardrails.DLP).To(Equal("intutic"))
		Expect(got.Spec.Guardrails.PromptInjection).To(Equal("none"))
		Expect(got.Spec.Guardrails.MaxLoopIterations).To(Equal(int32(50)))
		Expect(got.Spec.Model.Quantization).To(Equal("none"))
		Expect(got.Spec.Model.ScaleToZero).NotTo(BeNil())
		Expect(*got.Spec.Model.ScaleToZero).To(BeTrue())
	})
})

// Every one of these defaults to true, so each has to be a *bool: a plain `bool` with
// omitempty is dropped on the wire by a typed client when set to false, and the apiserver's
// structural defaulting then puts true back. The bug is invisible in YAML (kubectl sends
// secrets: false explicitly) and only bites typed clients — including this operator's own
// read-modify-write, which silently re-enabled scanning on a policy that had turned it off.
// Found live in envtest while writing M22's AgentCard tests.
var _ = Describe("true-defaulting optional bools survive a typed-client round trip", func() {
	It("keeps an explicit false through Create and Update", func() {
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "false-roundtrip", Namespace: "default"},
			Spec: platformv1alpha1.GuardrailPolicySpec{
				Provider:  "intutic",
				DLP:       platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(false)},
				Audit:     platformv1alpha1.GuardrailAuditSpec{OTel: ptr.To(false)},
				Intercept: platformv1alpha1.GuardrailInterceptSpec{MTLS: ptr.To(false)},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, gp)).To(Succeed()) })

		got := &platformv1alpha1.GuardrailPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gp), got)).To(Succeed())
		Expect(got.Spec.DLP.Secrets).To(Equal(ptr.To(false)), "dlp.secrets must stay false after Create")
		Expect(got.Spec.Audit.OTel).To(Equal(ptr.To(false)), "audit.otel must stay false after Create")
		Expect(got.Spec.Intercept.MTLS).To(Equal(ptr.To(false)), "intercept.mtls must stay false after Create")

		By("a read-modify-write that turns it off, the shape this operator itself uses")
		got.Spec.DLP.Secrets = ptr.To(false)
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		again := &platformv1alpha1.GuardrailPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gp), again)).To(Succeed())
		Expect(again.Spec.DLP.Secrets).To(Equal(ptr.To(false)), "dlp.secrets must survive a typed Update")
	})

	It("still defaults an unset field to true", func() {
		gp := &platformv1alpha1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "unset-defaults-true", Namespace: "default"},
			Spec:       platformv1alpha1.GuardrailPolicySpec{Provider: "intutic"},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, gp)).To(Succeed()) })

		got := &platformv1alpha1.GuardrailPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gp), got)).To(Succeed())
		Expect(got.Spec.DLP.Secrets).To(Equal(ptr.To(true)))
		Expect(got.Spec.Audit.OTel).To(Equal(ptr.To(true)))
		Expect(got.Spec.Intercept.MTLS).To(Equal(ptr.To(true)))
	})
})

var _ = Describe("ManagedAgent scale subresource", func() {
	It("supports get/update via the scale subresource", func() {
		ma := &platformv1alpha1.ManagedAgent{}
		Expect(yaml.Unmarshal(mustRead("../../test/fixtures/valid/managedagent-externalapi.yaml"), ma)).To(Succeed())
		ma.Name = "fixture-scale-smoke"

		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ma)).To(Succeed()) })

		scale := &autoscalingv1.Scale{}
		Expect(k8sClient.SubResource("scale").Get(ctx, ma, scale)).To(Succeed())
		Expect(scale.Spec.Replicas).To(Equal(int32(1)))

		scale.Spec.Replicas = 3
		Expect(k8sClient.SubResource("scale").Update(ctx, ma, client.WithSubResourceBody(scale))).To(Succeed())

		got := &platformv1alpha1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
		Expect(*got.Spec.Replicas).To(Equal(int32(3)))
	})
})

var _ = Describe("PRC provider list consistency", func() {
	It("keeps common_types.PRCProviders in sync with the ProviderPolicy CEL rule", func() {
		crdPath := filepath.Join("..", "..", "config", "crd", "bases", "platform.agentidp.io_providerpolicies.yaml")
		data := mustRead(crdPath)

		// Extract the bracketed CEL literal. YAML single-quoted scalars escape an
		// embedded "'" as "''", so controller-gen emits e.g. [''deepseek'',''qwen'',...]
		// rather than ['deepseek','qwen',...] — tolerate one or two quote characters.
		re := regexp.MustCompile(`\[('{1,2}[a-z]+'{1,2}(?:,\s*'{1,2}[a-z]+'{1,2})*)\]\.exists`)
		m := re.FindStringSubmatch(string(data))
		Expect(m).NotTo(BeNil(), "could not locate the PRC-provider CEL literal in %s", crdPath)

		itemRe := regexp.MustCompile(`'{1,2}([a-z]+)'{1,2}`)
		items := itemRe.FindAllStringSubmatch(m[1], -1)
		fromCEL := make([]string, 0, len(items))
		for _, it := range items {
			fromCEL = append(fromCEL, it[1])
		}
		slices.Sort(fromCEL)

		fromGo := slices.Clone(platformv1alpha1.PRCProviders)
		slices.Sort(fromGo)

		Expect(fromCEL).To(Equal(fromGo), "run `make manifests` after editing PRCProviders or the CEL rule")
	})
})
