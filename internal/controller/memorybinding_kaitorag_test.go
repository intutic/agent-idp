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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/memory"
	"github.com/intutic/agent-idp/pkg/memory/kaitorag"
)

// The kaito-rag provisioner (row 2, M20c) against the vendored RAGEngine CRD: the engine and its
// NetworkPolicy are rendered in the binding's namespace, Provision reports ErrProvisioning until
// KAITO's conditions and the engine's Deployment say it serves (both driven by hand here — no
// KAITO controller in envtest), the credential carries the engine's URL and index, and the
// MemoryClass rule refuses every embedder but the one KAITO honours.
var _ = Describe("kaito-rag provisioner", func() {
	const mcpNamespace = "kaitorag-system"

	newKaitoClass := func(name string, params map[string]string) *platformv1beta1.MemoryClass {
		class := &platformv1beta1.MemoryClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.MemoryClassSpec{
				Provider:   platformv1beta1.MemoryProviderKaitoRAG,
				Parameters: params,
				Provisioner: platformv1beta1.MemoryClassProvisioner{
					Endpoint:       "kaito.sh/ragengines",
					AdminSecretRef: platformv1beta1.MemoryClassAdminSecretRef{Name: "unused", Namespace: testDefaultNamespace},
				},
			},
		}
		return class
	}

	It("renders the engine and its policy, waits for readiness, then hands out the engine's URL and index", func() {
		suffix := randSuffix()
		class := newKaitoClass("mc-kaito-"+suffix, map[string]string{
			platformv1beta1.MemoryParamEmbeddingModel:        kaitorag.EmbeddingModel,
			platformv1beta1.MemoryParamPersistentVolumeClaim: "memory-index",
		})
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		mb := &platformv1beta1.MemoryBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "mb-kaito-" + suffix, Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.MemoryBindingSpec{AgentRef: "agent", MemoryClassRef: class.Name, Scope: "shared", DLPPolicyRef: "dlp"},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		p := &kaitorag.Provisioner{Client: k8sClient, MemoryMCPNamespace: mcpNamespace}

		By("first pass: the engine exists but is not ready")
		_, err := p.Provision(ctx, class, mb)
		Expect(errors.Is(err, memory.ErrProvisioning)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("ResourceReady"))

		engine := &unstructured.Unstructured{}
		engine.SetGroupVersionKind(kaitorag.RAGEngineGVK)
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: kaitorag.EngineName(mb)}
		Expect(k8sClient.Get(ctx, key, engine)).To(Succeed())
		model, _, _ := unstructured.NestedString(engine.Object, "spec", "embedding", "local", "modelID")
		Expect(model).To(Equal(kaitorag.EmbeddingModel))
		pvc, _, _ := unstructured.NestedString(engine.Object, "spec", "storage", "persistentVolume", "persistentVolumeClaim")
		Expect(pvc).To(Equal("memory-index"))
		_, hasCompute, _ := unstructured.NestedMap(engine.Object, "spec", "compute")
		Expect(hasCompute).To(BeFalse(), "the no-compute shape is the only portable one")
		Expect(engine.GetOwnerReferences()).To(HaveLen(1))
		Expect(engine.GetOwnerReferences()[0].Name).To(Equal(mb.Name))

		policy := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, key, policy)).To(Succeed())
		Expect(policy.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue("ragengine.kaito.io/name", kaitorag.EngineName(mb)))
		Expect(policy.Spec.Ingress).To(HaveLen(1))
		Expect(policy.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue(corev1.LabelMetadataName, mcpNamespace))
		Expect(policy.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))

		By("KAITO's conditions alone are not enough: the pod must be available")
		Expect(unstructured.SetNestedSlice(engine.Object, []any{
			map[string]any{"type": "ResourceReady", "status": "True", "reason": "x", "message": "", "lastTransitionTime": "2026-09-25T00:00:00Z"},
			map[string]any{"type": "ServiceReady", "status": "True", "reason": "x", "message": "", "lastTransitionTime": "2026-09-25T00:00:00Z"},
		}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, engine)).To(Succeed())
		_, err = p.Provision(ctx, class, mb)
		Expect(errors.Is(err, memory.ErrProvisioning)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("no Deployment"))

		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: kaitorag.EngineName(mb), Namespace: testDefaultNamespace, Labels: map[string]string{"ragengine.kaito.io/name": kaitorag.EngineName(mb)}},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To[int32](1),
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rag-" + suffix}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "rag-" + suffix}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "rag", Image: "rag:test"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, deploy) })
		_, err = p.Provision(ctx, class, mb)
		Expect(errors.Is(err, memory.ErrProvisioning)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("not available"))

		deploy.Status.AvailableReplicas = 1
		deploy.Status.Replicas = 1
		deploy.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, deploy)).To(Succeed())

		By("ready: the credential names the engine's Service and the binding's index")
		result, err := p.Provision(ctx, class, mb)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Collection).To(Equal(kaitorag.IndexName(mb)))
		Expect(string(result.Credential[kaitorag.CredentialKeyURL])).To(Equal("http://" + kaitorag.EngineName(mb) + "." + testDefaultNamespace + ".svc.cluster.local:80"))
		Expect(string(result.Credential[kaitorag.CredentialKeyIndex])).To(Equal(kaitorag.IndexName(mb)))
		Expect(string(result.Credential[memory.CredentialKeyProvider])).To(Equal(platformv1beta1.MemoryProviderKaitoRAG))
		Expect(string(result.Credential[memory.CredentialKeyEmbeddingModel])).To(Equal(kaitorag.EmbeddingModel))
		Expect(result.Credential).NotTo(HaveKey(memory.CredentialKeyEmbeddingEndpoint), "the engine embeds; memory-mcp must not")
		Expect(result.Embedding.Dimension).To(Equal(int32(kaitorag.EmbeddingDimension)))

		By("deprovisioning removes the engine and the policy")
		Expect(p.Deprovision(ctx, class, mb)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, engine)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, key, policy)).NotTo(Succeed())
	})

	It("counts the index's documents through the engine's listing endpoint", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/indexes/ns-mb/documents":
				_, _ = w.Write([]byte(`{"documents":[{"doc_id":"a","text":"t"}],"count":1,"total_items":7}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(srv.Close)
		n, err := kaitorag.DocumentCount(context.Background(), srv.Client(), srv.URL, "ns-mb")
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(int64(7)))
		n, err = kaitorag.DocumentCount(context.Background(), srv.Client(), srv.URL, "never-written")
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeZero(), "an index nothing was written to counts zero")
	})

	It("refuses a kaito-rag MemoryClass naming any other embedder (CEL)", func() {
		suffix := randSuffix()
		for _, params := range []map[string]string{
			{platformv1beta1.MemoryParamEmbeddingEndpoint: "http://litellm:4000/v1", platformv1beta1.MemoryParamEmbeddingModel: kaitorag.EmbeddingModel},
			{platformv1beta1.MemoryParamEmbeddingModel: "text-embedding-3-small"},
			{platformv1beta1.MemoryParamDimension: "1536"},
		} {
			class := newKaitoClass("mc-kaito-bad-"+suffix, params)
			Expect(k8sClient.Create(ctx, class)).NotTo(Succeed(), "params %v", params)
		}
		ok := newKaitoClass("mc-kaito-ok-"+suffix, map[string]string{platformv1beta1.MemoryParamEmbeddingModel: kaitorag.EmbeddingModel, platformv1beta1.MemoryParamDimension: "384"})
		Expect(k8sClient.Create(ctx, ok)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ok) })
		bare := newKaitoClass("mc-kaito-bare-"+suffix, nil)
		Expect(k8sClient.Create(ctx, bare)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, bare) })
	})
})
