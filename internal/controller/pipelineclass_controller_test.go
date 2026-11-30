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
	"errors"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

var _ = Describe("PipelineClass and the builds it runs (M62)", func() {
	ctx := context.Background()

	// kfpServer answers Kubeflow's health check while healthy is true.
	kfpServer := func(healthy *bool) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/apis/v2beta1/healthz" || !*healthy {
				http.Error(w, "{}", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("{}"))
		}))
		DeferCleanup(srv.Close)
		return srv
	}

	reconcileClass := func(class *platformv1beta1.PipelineClass) *platformv1beta1.PipelineClass {
		r := &PipelineClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: class.Name}})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.PipelineClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, got)).To(Succeed())
		return got
	}

	newKubeflowClass := func(endpoint string) *platformv1beta1.PipelineClass {
		class := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "kfp-" + randSuffix()},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow,
				KubeflowPipelines: &platformv1beta1.PipelineClassKubeflow{Endpoint: endpoint}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		return class
	}

	It("is Ready where its engine answers, and refuses a provider change or a block that does not match", func() {
		argo := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "argo-" + randSuffix()},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderArgo}}
		Expect(k8sClient.Create(ctx, argo)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, argo) })
		Expect(apimeta.IsStatusConditionTrue(reconcileClass(argo).Status.Conditions, "Ready")).To(BeTrue(),
			"envtest serves Argo's Workflow CRD (test/crds/external)")

		healthy := true
		srv := kfpServer(&healthy)
		class := newKubeflowClass(srv.URL)
		Expect(apimeta.IsStatusConditionTrue(reconcileClass(class).Status.Conditions, "Ready")).To(BeTrue())
		Expect(class.Spec.KubeflowPipelines.Namespace).To(Equal("kubeflow"), "defaulted")

		healthy = false
		cond := apimeta.FindStatusCondition(reconcileClass(class).Status.Conditions, "Ready")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ProviderUnreachable"))

		bad := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "nob-" + randSuffix()},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow}}
		Expect(k8sClient.Create(ctx, bad)).To(MatchError(ContainSubstring("set kubeflowPipelines exactly when")))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: class.Name}, class)).To(Succeed())
		class.Spec.KubeflowPipelines.Endpoint = "http://elsewhere:8888"
		Expect(k8sClient.Update(ctx, class)).To(MatchError(ContainSubstring("endpoint is immutable")))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: argo.Name}, argo)).To(Succeed())
		argo.Spec.Provider = platformv1beta1.PipelineProviderKubeflow
		argo.Spec.KubeflowPipelines = &platformv1beta1.PipelineClassKubeflow{Endpoint: srv.URL}
		Expect(k8sClient.Update(ctx, argo)).To(MatchError(ContainSubstring("provider is immutable")))
	})

	It("takes a Data Science Pipelines application in place of an endpoint, and not both", func() {
		k := func(endpoint, dspa string) *platformv1beta1.PipelineClass {
			return &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "dsp-" + randSuffix()},
				Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow,
					KubeflowPipelines: &platformv1beta1.PipelineClassKubeflow{Endpoint: endpoint, DataSciencePipelinesApplication: dspa, Namespace: "team-a"}}}
		}
		Expect(k8sClient.Create(ctx, k("http://ml-pipeline.kubeflow.svc:8888", "dspa"))).To(MatchError(ContainSubstring("set exactly one of endpoint or dataSciencePipelinesApplication")))
		Expect(k8sClient.Create(ctx, k("", ""))).To(MatchError(ContainSubstring("set exactly one of endpoint or dataSciencePipelinesApplication")))
		class := k("", "dspa")
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		Expect(KubeflowEndpoint(class.Spec.KubeflowPipelines)).To(Equal("https://ds-pipeline-dspa.team-a.svc.cluster.local:8443"))
		r := KubeflowRunner(class.Spec.KubeflowPipelines)
		Expect(r.TokenFile).To(Equal(serviceAccountTokenFile), "the operator's own token, which its ClusterRole lets through kube-rbac-proxy")
		Expect(r.CAFile).To(Equal(serviceCAFile))
		class.Spec.KubeflowPipelines.DataSciencePipelinesApplication = "other"
		Expect(k8sClient.Update(ctx, class)).To(MatchError(ContainSubstring("dataSciencePipelinesApplication is immutable")))
	})

	It("runs a build named to a kubeflow-pipelines class on its runner, waits for the class, and cancels there", func() {
		createBase := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: "qwen-0.5b", Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{Type: "huggingface", Ref: "Qwen/Qwen2.5-0.5B-Instruct"}, Format: "safetensors"},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, createBase))).To(Succeed())

		healthy := false
		srv := kfpServer(&healthy)
		className := "kfp-build-" + randSuffix()
		name := "kfp-" + randSuffix()
		mb := &platformv1beta1.ModelBuild{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelBuildSpec{Method: "unsloth-qlora", Base: platformv1beta1.ModelBuildBase{ArtifactRef: "qwen-0.5b"},
				Exports:     []platformv1beta1.ModelBuildExport{{Format: "lora", Target: "vllm-dynamic-lora"}},
				PipelineRef: "agentidp-finetune-stub", PipelineClassName: className},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())

		argo, kfp := newFakePipelineRunner(), newFakePipelineRunner()
		var gotEndpoint string
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: argo,
			Kubeflow: func(k *platformv1beta1.PipelineClassKubeflow) pipelinerunner.Runner {
				gotEndpoint = k.Endpoint
				return kfp
			}}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		reason := func() string {
			Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
			c := apimeta.FindStatusCondition(mb.Status.Conditions, platformv1beta1.ConditionTrainingComplete)
			if c == nil {
				return ""
			}
			return c.Reason
		}
		_, err := r.Reconcile(ctx, req) // finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason()).To(Equal("PipelineClassNotFound"))

		class := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: className},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow,
				KubeflowPipelines: &platformv1beta1.PipelineClassKubeflow{Endpoint: srv.URL}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		reconcileClass(class)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason()).To(Equal("PipelineClassNotReady"))

		healthy = true
		reconcileClass(class)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: testDefaultNamespace, Name: name}
		Expect(kfp.runs).To(HaveKey(ownerKey(owner)), "submitted on the class's runner")
		Expect(argo.runs).To(BeEmpty(), "and not on the platform's Argo")
		Expect(gotEndpoint).To(Equal(srv.URL))
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(mb.Status.Phase).To(Equal(platformv1beta1.PhaseProvisioning))

		mb.Spec.PipelineClassName = "another"
		Expect(k8sClient.Update(ctx, mb)).To(MatchError(ContainSubstring("pipelineClassName is immutable")))

		ref := kfp.runs[ownerKey(owner)]
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		Expect(k8sClient.Delete(ctx, mb)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(kfp.cancelled[ref.Name]).To(BeTrue(), "deletion terminates the Kubeflow run")
	})

	It("gives every tenant a LocalQueue in each kubeflow-pipelines class's namespace that exists", func() {
		pipelinesNS := "agentidp-pipelines-test-" + randSuffix()
		kubeflowNS := "kubeflow-test-" + randSuffix()
		for _, ns := range []string{pipelinesNS, kubeflowNS} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })
		}
		for _, ns := range []string{kubeflowNS, "not-installed-" + randSuffix()} {
			class := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "kfp-" + randSuffix()},
				Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow,
					KubeflowPipelines: &platformv1beta1.PipelineClassKubeflow{Endpoint: "http://ml-pipeline.kubeflow.svc:8888", Namespace: ns}}}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		}

		name := "tenant-kfp-" + randSuffix()
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.TenantSpec{Quotas: platformv1beta1.TenantQuotas{MaxGPUs: 1}}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			KueueEnabled: true, KueueFlavorName: "test-flavor", PipelinesNamespace: pipelinesNS}
		key := reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}
		_, err := r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred(), "a class whose namespace does not exist yet is skipped")

		for _, ns := range []string{pipelinesNS, kubeflowNS} {
			lq := &unstructured.Unstructured{}
			lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pkgkueue.QueueName(name), Namespace: ns}, lq)).To(Succeed(), ns)
		}
	})
	It("keeps a class while a build names it, retries cancelling a run the engine refused, and makes the fallback queue", func() {
		ns := "kubeflow-fb-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })
		healthy := true
		srv := kfpServer(&healthy)
		class := &platformv1beta1.PipelineClass{ObjectMeta: metav1.ObjectMeta{Name: "kfp-fin-" + randSuffix()},
			Spec: platformv1beta1.PipelineClassSpec{Provider: platformv1beta1.PipelineProviderKubeflow,
				KubeflowPipelines: &platformv1beta1.PipelineClassKubeflow{Endpoint: srv.URL, Namespace: ns}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		cr := &PipelineClassReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			KueueEnabled: true, DefaultKueueQueue: "default"}
		creq := reconcile.Request{NamespacedName: types.NamespacedName{Name: class.Name}}
		_, err := cr.Reconcile(ctx, creq)
		Expect(err).NotTo(HaveOccurred())
		lq := &unstructured.Unstructured{}
		lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "default", Namespace: ns}, lq)).To(Succeed(),
			"builds with no tenant are labelled with the fallback queue")

		createBase := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: "qwen-0.5b", Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{Type: "huggingface", Ref: "Qwen/Qwen2.5-0.5B-Instruct"}, Format: "safetensors"},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, createBase))).To(Succeed())
		name := "kfp-fin-" + randSuffix()
		mb := &platformv1beta1.ModelBuild{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelBuildSpec{Method: "unsloth-qlora", Base: platformv1beta1.ModelBuildBase{ArtifactRef: "qwen-0.5b"},
				Exports:     []platformv1beta1.ModelBuildExport{{Format: "lora", Target: "vllm-dynamic-lora"}},
				PipelineRef: "agentidp-finetune-stub", PipelineClassName: class.Name},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		kfp := &failingCancelRunner{fakePipelineRunner: newFakePipelineRunner(), fail: true}
		r := &ModelBuildReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: newFakePipelineRunner(),
			Kubeflow: func(*platformv1beta1.PipelineClassKubeflow) pipelinerunner.Runner { return kfp }}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(kfp.runs).To(HaveLen(1))

		By("deleting the class while the build names it: it stays")
		Expect(k8sClient.Delete(ctx, class)).To(Succeed())
		_, err = cr.Reconcile(ctx, creq)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, creq.NamespacedName, class)).To(Succeed())

		By("deleting the build while the engine refuses the cancel: the build stays and retries")
		Expect(k8sClient.Delete(ctx, mb)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, mb)).To(Succeed())
		kfp.fail = false
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(kfp.cancelled).To(HaveLen(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, req.NamespacedName, mb))).To(BeTrue())

		By("then the class goes")
		_, err = cr.Reconcile(ctx, creq)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, creq.NamespacedName, class))).To(BeTrue())
	})
})

// failingCancelRunner fails Cancel while fail is set.
type failingCancelRunner struct {
	*fakePipelineRunner
	fail bool
}

func (f *failingCancelRunner) Cancel(ctx context.Context, ref pipelinerunner.RunRef) error {
	if f.fail {
		return errors.New("kubeflow pipelines answered 503")
	}
	return f.fakePipelineRunner.Cancel(ctx, ref)
}
