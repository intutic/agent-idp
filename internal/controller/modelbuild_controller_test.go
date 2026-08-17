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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/pipelinerunner"
)

var _ = Describe("ModelBuildReconciler", func() {
	ctx := context.Background()

	newBuild := func(name string) *platformv1alpha1.ModelBuild {
		return &platformv1alpha1.ModelBuild{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ModelBuildSpec{
				Method:      "unsloth-qlora",
				Base:        platformv1alpha1.ModelBuildBase{ArtifactRef: "qwen-0.5b"},
				Exports:     []platformv1alpha1.ModelBuildExport{{Format: "lora", Target: "vllm-dynamic-lora"}},
				PipelineRef: "aidp-finetune-export-publish",
			},
		}
	}

	It("does nothing but add the finalizer when no Runner is configured", func() {
		name := "no-runner-" + randSuffix()
		mb := newBuild(name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.Phase).To(BeEmpty())
	})

	It("submits spec.pipelineRef and reports TrainingComplete on success", func() {
		name := "success-" + randSuffix()
		mb := newBuild(name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		runner := newFakePipelineRunner()
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req) // finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req) // submits
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.WorkflowRef).To(ContainSubstring(mb.Spec.PipelineRef))
		Expect(mb.Status.Phase).To(Equal(platformv1alpha1.PhaseProvisioning))

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{}, "")

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.Phase).To(Equal(platformv1alpha1.PhaseReady))
		cond := apimeta.FindStatusCondition(mb.Status.Conditions, platformv1alpha1.ConditionTrainingComplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("BuildSucceeded"))
	})

	It("publishes one ModelArtifact per spec.exports entry on success, owned by the ModelBuild", func() {
		name := "publish-" + randSuffix()
		mb := newBuild(name)
		mb.Spec.Exports = []platformv1alpha1.ModelBuildExport{
			{Format: "lora", Target: "vllm-dynamic-lora"},
			{Format: "gguf", Target: "ollama", Quant: "Q4_K_M"},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		runner := newFakePipelineRunner()
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req) // finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req) // submits
		Expect(err).NotTo(HaveOccurred())

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{}, "")

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.Phase).To(Equal(platformv1alpha1.PhaseReady))
		Expect(mb.Status.ExportedArtifactRefs).To(Equal([]string{name + "-export-0", name + "-export-1"}))

		var lora platformv1alpha1.ModelArtifact
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-export-0"}, &lora)).To(Succeed())
		Expect(lora.Spec.Format).To(Equal("lora"))
		Expect(lora.Spec.Quantization).To(Equal("none"))
		Expect(lora.Spec.Source.Type).To(Equal("s3"))
		Expect(lora.Spec.Provenance.SHA256).To(BeEmpty(), "must be unset so onboarding trust-on-first-use applies, not a checksum check against nothing")
		Expect(lora.OwnerReferences).To(HaveLen(1))
		Expect(lora.OwnerReferences[0].Name).To(Equal(name))

		var gguf platformv1alpha1.ModelArtifact
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: name + "-export-1"}, &gguf)).To(Succeed())
		Expect(gguf.Spec.Format).To(Equal("gguf"))
		Expect(gguf.Spec.Quantization).To(Equal("gguf"))

		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &lora) })
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &gguf) })

		By("not re-creating on a later reconcile once already published")
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.ExportedArtifactRefs).To(Equal([]string{name + "-export-0", name + "-export-1"}))
	})

	It("reports BuildFailed when the pipeline run fails", func() {
		name := "fail-" + randSuffix()
		mb := newBuild(name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		runner := newFakePipelineRunner()
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, nil, "training step exited 1")

		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.Phase).To(Equal(platformv1alpha1.PhaseFailed))
		cond := apimeta.FindStatusCondition(mb.Status.Conditions, platformv1alpha1.ConditionTrainingComplete)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("BuildFailed"))
		Expect(cond.Message).To(Equal("training step exited 1"))
	})

	It("cancels the in-flight run on deletion", func() {
		name := "cancel-" + randSuffix()
		mb := newBuild(name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())

		runner := newFakePipelineRunner()
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
		ref := runner.runs[ownerKey(owner)]

		Expect(k8sClient.Delete(ctx, mb)).To(Succeed())
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(runner.cancelled[ref.Name]).To(BeTrue())
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(HaveOccurred())
	})

	Context("Kueue queue-name resolution (M12e)", func() {
		It("submits with no queue name when KueueEnabled is false", func() {
			name := "kueue-disabled-" + randSuffix()
			mb := newBuild(name)
			Expect(k8sClient.Create(ctx, mb)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

			runner := newFakePipelineRunner()
			r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
			_, _ = r.Reconcile(ctx, req)
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
			Expect(runner.queueNames[ownerKey(owner)]).To(BeEmpty())
		})

		It("falls back to DefaultKueueQueue when no Workspace is bound to the build's namespace", func() {
			name := "kueue-no-workspace-" + randSuffix()
			mb := newBuild(name)
			Expect(k8sClient.Create(ctx, mb)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

			runner := newFakePipelineRunner()
			r := &ModelBuildReconciler{
				Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner,
				KueueEnabled: true, DefaultKueueQueue: "default",
			}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
			_, _ = r.Reconcile(ctx, req)
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
			Expect(runner.queueNames[ownerKey(owner)]).To(Equal("default"))
		})

		It("resolves the Workspace's tenantRef into a per-tenant queue name", func() {
			ns := "modelbuild-tenant-ns-" + randSuffix()
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })

			ws := &platformv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: ns, Namespace: ns},
				Spec:       platformv1alpha1.WorkspaceSpec{TenantRef: "acme"},
			}
			Expect(k8sClient.Create(ctx, ws)).To(Succeed())

			mb := newBuild("kueue-tenant-" + randSuffix())
			mb.Namespace = ns
			Expect(k8sClient.Create(ctx, mb)).To(Succeed())

			runner := newFakePipelineRunner()
			r := &ModelBuildReconciler{
				Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner,
				KueueEnabled: true, DefaultKueueQueue: "default",
			}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: mb.Name}}
			_, _ = r.Reconcile(ctx, req)
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: ns, Name: mb.Name}
			Expect(runner.queueNames[ownerKey(owner)]).To(Equal("tenant-acme"))
		})
	})
})
