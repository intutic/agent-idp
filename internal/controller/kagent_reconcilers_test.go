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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// These specs exercise KagentModelReconciler/KagentHarnessReconciler against the real
// kagent.dev CRDs vendored in test/crds/external (no live kagent controller runs under
// envtest, so "ready" is simulated by patching status.conditions directly, the same way a
// real kagent reconciler would).

func newKagentTestAgent(name string) *platformv1beta1.ManagedAgent {
	return &platformv1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
		Spec: platformv1beta1.ManagedAgentSpec{
			Harness: platformv1beta1.HarnessSpec{
				Type:          platformv1beta1.HarnessTypeDeclarative,
				SystemMessage: "You are a helpful assistant.",
			},
			Model: platformv1beta1.ModelSpec{
				Backend:      platformv1beta1.ModelBackendExternalAPI,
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
			conditionKeyType:     condType,
			conditionKeyStatus:   string(metav1.ConditionTrue),
			"reason":             "Test",
			conditionKeyMessage:  "set by test",
			"lastTransitionTime": metav1.Now().Format("2006-01-02T15:04:05Z"),
		},
	}
	Expect(unstructured.SetNestedSlice(u.Object, conditions, "status", "conditions")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
}

// fakeLiteLLMKeyServer is a minimal in-memory stand-in for LiteLLM's key management API —
// enough to exercise ensureLiteLLMVirtualKeySecret's create-then-update flow
// without a live proxy. Returns the generated keys keyed by alias, for assertions.
func fakeLiteLLMKeyServer() (*httptest.Server, *map[string]string) {
	keys := map[string]string{}
	generated := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/key/generate", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			KeyAlias string `json:"key_alias"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, exists := keys[req.KeyAlias]; exists {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "already exists", "code": "400"},
			})
			return
		}
		generated++
		key := fmt.Sprintf("sk-fake-%s-%d", req.KeyAlias, generated)
		keys[req.KeyAlias] = key
		_ = json.NewEncoder(w).Encode(map[string]any{"key": key})
	})
	mux.HandleFunc("/key/update", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/key/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			KeyAliases []string `json:"key_aliases"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, alias := range req.KeyAliases {
			delete(keys, alias)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted_keys": req.KeyAliases})
	})
	srv := httptest.NewServer(mux)
	return srv, &keys
}

var _ = Describe("KagentModelReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	// newServingPool creates a Standalone ModelPool of the given engine and, when serving is
	// set, stamps the status a live pool reaches (Serving=True, servingEndpoint, and the router
	// name when registered) — envtest runs no Deployment controller, so the status is written
	// here the way ModelPoolReconciler would.
	newServingPool := func(name, engine string, serving, registered bool) *platformv1beta1.ModelPool {
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelPoolSpec{
				BaseModel: "qwen-0.5b", ArtifactRef: "unused",
				Serving: platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: engine},
			},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		if serving {
			pool.Status.ServingEndpoint = "http://" + name + "-standalone." + testDefaultNamespace + ".svc.cluster.local:11434/v1"
			apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
				Type: platformv1beta1.ConditionServing, Status: metav1.ConditionTrue, Reason: "DeploymentReady"})
			if registered {
				pool.Status.LiteLLMModelName = litellm.PoolModelName(testDefaultNamespace, name)
			}
			Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		}
		return pool
	}
	ollamaAgent := func(name, poolRef string) *platformv1beta1.ManagedAgent {
		ma := newKagentTestAgent(name)
		ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendOllama, ModelPoolRef: poolRef}
		return ma
	}

	It("reports why a self-hosted agent's pool cannot serve it yet: missing, wrong engine, not Serving, not registered", func() {
		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ollamaAgent("model-nopool-"+randSuffix(), "no-such-pool"))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ModelPoolNotFound"))

		vllmPool := newServingPool("vllm-pool-"+randSuffix(), platformv1beta1.ServingEngineVLLM, true, true)
		outcome, err = r.Reconcile(ctx, ollamaAgent("model-mismatch-"+randSuffix(), vllmPool.Name))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("ModelPoolEngineMismatch"))
		Expect(outcome.Message).To(ContainSubstring("needs a pool running ollama"))

		coldPool := newServingPool("cold-pool-"+randSuffix(), platformv1beta1.ServingEngineOllama, false, false)
		outcome, err = r.Reconcile(ctx, ollamaAgent("model-cold-"+randSuffix(), coldPool.Name))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("ModelPoolNotServing"))

		srv, _ := fakeLiteLLMKeyServer()
		defer srv.Close()
		routed := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1"}
		unregistered := newServingPool("unreg-pool-"+randSuffix(), platformv1beta1.ServingEngineOllama, true, false)
		outcome, err = routed.Reconcile(ctx, ollamaAgent("model-unreg-"+randSuffix(), unregistered.Name))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("ModelPoolNotRegistered"))
	})

	It("renders a self-hosted agent's ModelConfig against its pool: the pool's own endpoint without a router, the router name with one", func() {
		pool := newServingPool("ollama-pool-"+randSuffix(), platformv1beta1.ServingEngineOllama, true, true)

		By("no router: the ModelConfig points straight at the pool and requests its baseModel")
		ma := ollamaAgent("model-direct-"+randSuffix(), pool.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier}
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("ModelConfigNotAccepted"), "kagent has not accepted it yet in envtest")
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.ModelConfigGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		model, _, _ := unstructured.NestedString(live.Object, "spec", "model")
		Expect(model).To(Equal("qwen-0.5b"))
		provider, _, _ := unstructured.NestedString(live.Object, "spec", "provider")
		Expect(provider).To(Equal(kagent.ProviderOpenAI))
		baseURL, _, _ := unstructured.NestedString(live.Object, "spec", "openAI", "baseUrl")
		Expect(baseURL).To(Equal(pool.Status.ServingEndpoint))

		By("with a router: the key is scoped to the pool's router name and the ModelConfig requests it through LiteLLM")
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()
		routed := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1"}
		_, err = routed.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		model, _, _ = unstructured.NestedString(live.Object, "spec", "model")
		Expect(model).To(Equal(litellm.PoolModelName(testDefaultNamespace, pool.Name)))
		baseURL, _, _ = unstructured.NestedString(live.Object, "spec", "openAI", "baseUrl")
		Expect(baseURL).To(Equal(srv.URL + "/v1"))
		Expect(routed.Teardown(ctx, ma)).To(Succeed())
	})

	It("applies a ModelConfig and reports not-ready until kagent sets Accepted=True", func() {
		ma := newKagentTestAgent("model-ready-" + randSuffix())
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier}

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

	It("routes through a LiteLLM virtual key when LiteLLM is configured, creating the Secret once", func() {
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()

		ma := newKagentTestAgent("model-litellm-" + randSuffix())
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		ma.Spec.TenantRef = tenant.Name
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2,
			Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1",
		}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)))

		secretName := litellm.KeyAlias(ma.Namespace, ma.Name)
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: secretName}, secret)).To(Succeed())
		Expect(string(secret.Data[kagent.APIKeySecretKey])).To(Equal((*keys)[secretName]))

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.ModelConfigGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		apiKeySecret, _, _ := unstructured.NestedString(live.Object, "spec", "apiKeySecret")
		Expect(apiKeySecret).To(Equal(secretName))
		baseURL, _, _ := unstructured.NestedString(live.Object, "spec", "anthropic", "baseUrl")
		Expect(baseURL).To(Equal(srv.URL + "/v1"))

		By("a second reconcile does not create a second Secret or re-request a key")
		generateCallsBefore := len(*keys)
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveLen(generateCallsBefore), "no new key should be generated on a repeat reconcile")

		By("tearing down deletes the LiteLLM key")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
	})

	It("points a kagent-routed agent's ModelConfig at its guardian Deployment when its GuardrailPolicy resolves", func() {
		srv, _ := fakeLiteLLMKeyServer()
		defer srv.Close()
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "guardrails-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.GuardrailPolicySpec{DLP: platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newKagentTestAgent("model-guardian-" + randSuffix())
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: "intutic"}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2, Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1"}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.ModelConfigGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		apiKeySecret, _, _ := unstructured.NestedString(live.Object, "spec", "apiKeySecret")
		Expect(apiKeySecret).To(Equal(ma.Name+"-guardian-placeholder"), "kagent's pod never holds the real key")
		baseURL, _, _ := unstructured.NestedString(live.Object, "spec", "anthropic", "baseUrl")
		Expect(baseURL).To(Equal(GuardianProxyURL(ma)))
		placeholder := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: apiKeySecret}, placeholder)).To(Succeed())
		Expect(string(placeholder.Data[kagent.APIKeySecretKey])).To(Equal(guardianPlaceholderValue))
	})

	It("revokes the agent's LiteLLM key when its tenant's residency forbids the provider, and re-mints it once allowed", func() {
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()

		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "residency-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		ma := newKagentTestAgent("model-residency-" + randSuffix())
		ma.Spec.TenantRef = tenant.Name
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &KagentModelReconciler{KagentAPI: kagent.V1alpha2,
			Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1",
		}
		alias := litellm.KeyAlias(ma.Namespace, ma.Name)
		setResidency := func(residency string) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
			tenant.Spec.Residency = residency
			Expect(k8sClient.Update(ctx, tenant)).To(Succeed())
		}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveKey(alias))

		By("the tenant becomes EU-resident: anthropic is US-hosted, so the key is revoked")
		setResidency("eu")
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ProviderPolicyDenied"))
		Expect(outcome.Message).To(ContainSubstring(`provider "anthropic" is hosted in US`))
		Expect(*keys).NotTo(HaveKey(alias))

		By("the residency is lifted: a new key is minted and written over the revoked one")
		setResidency("US")
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveKey(alias))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: alias}, secret)).To(Succeed())
		Expect(string(secret.Data[kagent.APIKeySecretKey])).To(Equal((*keys)[alias]))
	})
})

var _ = Describe("KagentHarnessReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	It("runs a HarnessClass type as a BYO Agent on the class's image and defaults, and reports HarnessClassNotFound without the class", func() {
		ma := newKagentTestAgent("harness-class-" + randSuffix())
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "OpenHands",
			Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "debug"}}}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := &KagentHarnessReconciler{Kagent: KagentOptions{API: kagent.V1alpha2}, Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal(reasonHarnessClassNotFound))

		class := &platformv1beta1.HarnessClass{
			ObjectMeta: metav1.ObjectMeta{Name: "openhands"},
			Spec: platformv1beta1.HarnessClassSpec{
				Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/intutic/harness-openhands", Tag: "dev"},
				Defaults: platformv1beta1.HarnessClassDefaults{Command: []string{"python", "main.py"},
					Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "info"}, {Name: "MODE", Value: "coding"}}},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.AgentGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.AgentName(ma)}, live)).To(Succeed())
		image, _, _ := unstructured.NestedString(live.Object, "spec", "byo", "deployment", "image")
		Expect(image).To(Equal("ghcr.io/intutic/harness-openhands:dev"))
		cmd, _, _ := unstructured.NestedString(live.Object, "spec", "byo", "deployment", "cmd")
		Expect(cmd).To(Equal("python"), "the class's default command")
		env, _, _ := unstructured.NestedSlice(live.Object, "spec", "byo", "deployment", "env")
		values := map[string]any{}
		for _, e := range env {
			m := e.(map[string]any)
			values[m["name"].(string)] = m["value"]
		}
		Expect(values).To(HaveKeyWithValue("LOG_LEVEL", "debug"), "the agent's env wins over the class's")
		Expect(values).To(HaveKeyWithValue("MODE", "coding"), "the class's other defaults stay")
	})

	It("defers to the sandbox sub-reconciler entirely when sandbox.enabled is true", func() {
		ma := newKagentTestAgent("harness-sandboxed-" + randSuffix())
		ma.Spec.Harness.Type = platformv1beta1.HarnessTypeCustom
		ma.Spec.Harness.Image = testHarnessEchoImage
		ma.Spec.Sandbox.Enabled = ptr.To(true)
		r := &KagentHarnessReconciler{Kagent: KagentOptions{API: kagent.V1alpha2}, Client: k8sClient, Applier: applier}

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

		r := &KagentHarnessReconciler{Kagent: KagentOptions{API: kagent.V1alpha2}, Client: k8sClient, Applier: applier}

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

	It("reports kagent 0.10's Agent Deployment through the scale subresource's status, and no replicas for a sandboxed agent", func() {
		ma := newKagentTestAgent("harness-scale-" + randSuffix())
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		ma.Status.Replicas, ma.Status.Selector = 3, "stale"
		r := &KagentHarnessReconciler{Kagent: KagentOptions{API: kagent.V1alpha2}, Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(ma.Status.Replicas).To(BeZero(), "no Deployment yet: no replicas")
		Expect(ma.Status.Selector).To(Equal(platformv1beta1.LabelAgent + "=" + ma.Name))

		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: kagent.AgentName(ma), Namespace: ma.Namespace},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": ma.Name}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": ma.Name}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "agent"}}}},
			},
		}
		Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, dep) })
		dep.Status.Replicas, dep.Status.ReadyReplicas = 2, 2
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(ma.Status.Replicas).To(Equal(int32(2)))

		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessEchoImage}
		ma.Spec.Sandbox.Enabled = ptr.To(true)
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(ma.Status.Replicas).To(BeZero())
		Expect(ma.Status.Selector).To(BeEmpty(), "one sandbox per agent or per session: nothing for an autoscaler to scale")
	})
})

var _ = Describe("KagentHarnessReconciler (kagent v1alpha3: AgentTemplate + Harness)", func() {
	const adkImage = "ghcr.io/kagent-dev/kagent/golang-adk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	v1Options := func() KagentOptions {
		return KagentOptions{API: kagent.V1alpha3, WorkerPool: "kagent-default", SnapshotLocation: "s3://ate-snapshots/test", ADKImage: adkImage}
	}
	newReconciler := func(o KagentOptions) *KagentHarnessReconciler {
		return &KagentHarnessReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), Kagent: o}
	}
	get := func(gvk schema.GroupVersionKind, ns, name string) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		return u, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u)
	}
	// The namespace's Substrate WorkerPool, which the Workspace reconciler provisions live and
	// the harness facet requires (kagent resolves workerPoolRef in the agent's namespace).
	workerPool := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "ate.dev/v1alpha1", "kind": "WorkerPool",
			"metadata": map[string]any{"name": "kagent-default", "namespace": testDefaultNamespace},
			"spec":     map[string]any{"replicas": int64(1), "sandboxClasses": []any{map[string]any{"name": "gvisor"}}, "workerImage": "ghcr.io/kagent-dev/substrate/ateworker-gvisor:test"},
		}}
	}
	BeforeEach(func() {
		if err := k8sClient.Create(ctx, workerPool()); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("reports WorkerPoolMissing, not a kagent error, when the namespace has no Substrate pool", func() {
		Expect(k8sClient.Delete(ctx, workerPool())).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Create(ctx, workerPool()) })
		ma := newTestManagedAgent("v1-nopool-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		outcome, err := newReconciler(v1Options()).Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("WorkerPoolMissing"))
		Expect(outcome.Message).To(ContainSubstring("create a Workspace"))
	})

	It("renders a Harness, an AgentTemplate and the Agent naming both, reports readiness from the Agent's status, and tears all three down", func() {
		ma := newTestManagedAgent("v1-declarative-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := newReconciler(v1Options())

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("AgentNotReady"))
		Expect(outcome.Message).To(ContainSubstring("no Ready condition"))
		Expect(ma.Status.Endpoint).To(Equal("grpc://kagent-controller.kagent.svc.cluster.local:8083"))

		harnessObj, err := get(kagent.V1alpha3.HarnessGVK(), ma.Namespace, kagent.HarnessName(ma))
		Expect(err).NotTo(HaveOccurred())
		image, _, _ := unstructured.NestedString(harnessObj.Object, "spec", "workload", "image")
		Expect(image).To(Equal(adkImage))
		Expect(harnessObj.GetOwnerReferences()).To(HaveLen(1))

		template, err := get(kagent.V1alpha3.AgentTemplateGVK(), ma.Namespace, kagent.AgentTemplateName(ma))
		Expect(err).NotTo(HaveOccurred())
		Expect(template.GetLabels()).To(HaveKeyWithValue(kagent.AgentLabelKey, ma.Name))
		model, _, _ := unstructured.NestedString(template.Object, "spec", "modelConfig", "name")
		Expect(model).To(Equal(kagent.ModelConfigName(ma)))
		_, agentErr := get(kagent.V1alpha2.AgentGVK(), ma.Namespace, kagent.AgentName(ma))
		Expect(apierrors.IsNotFound(agentErr)).To(BeTrue(), "no v1alpha2 Agent on the v1alpha3 path")
		agent, err := get(kagent.V1alpha3.AgentGVK(), ma.Namespace, kagent.AgentName(ma))
		Expect(err).NotTo(HaveOccurred())
		harnessRef, _, _ := unstructured.NestedString(agent.Object, "spec", "harnessRef", "name")
		templateRef, _, _ := unstructured.NestedString(agent.Object, "spec", "template", "ref", "name")
		Expect(harnessRef).To(Equal(kagent.HarnessName(ma)))
		Expect(templateRef).To(Equal(kagent.AgentTemplateName(ma)))

		By("kagent compiles the Agent: Ready")
		Expect(unstructured.SetNestedField(agent.Object, "abc", "status", "latestSuccessfulRevision")).To(Succeed())
		Expect(unstructured.SetNestedSlice(agent.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready",
			"message": "runtime revision abc is ready", "lastTransitionTime": "2026-10-20T00:00:00Z", "observedGeneration": int64(1)}},
			"status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, agent)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("AgentReady"))
		Expect(outcome.Message).To(ContainSubstring("abc"))

		Expect(r.Teardown(ctx, ma)).To(Succeed())
		_, err = get(kagent.V1alpha3.AgentGVK(), ma.Namespace, kagent.AgentName(ma))
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		_, err = get(kagent.V1alpha3.HarnessGVK(), ma.Namespace, kagent.HarnessName(ma))
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		_, err = get(kagent.V1alpha3.AgentTemplateGVK(), ma.Namespace, kagent.AgentTemplateName(ma))
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("runs a harness of the platform's own as a byo Harness through arc-kagent-bridge, and reports missing inputs", func() {
		const echo = "localhost:5001/harness-echo@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		ma := newTestManagedAgent("v1-custom-" + randSuffix())
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: echo,
			Command: []string{"/harness-echo"}, Args: []string{"-v"}, Env: []platformv1beta1.HarnessEnvVar{{Name: "ECHO_DEBUG", Value: "1"}}}
		ma.Spec.Sandbox.Enabled = ptr.To(false)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := newReconciler(v1Options())
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("AgentNotReady"))

		harnessObj, err := get(kagent.V1alpha3.HarnessGVK(), ma.Namespace, kagent.HarnessName(ma))
		Expect(err).NotTo(HaveOccurred())
		_, byo, _ := unstructured.NestedMap(harnessObj.Object, "spec", "byo")
		Expect(byo).To(BeTrue(), "a byo Harness, not kagent's own runtime")
		image, _, _ := unstructured.NestedString(harnessObj.Object, "spec", "workload", "image")
		Expect(image).To(Equal(echo))
		command, _, _ := unstructured.NestedStringSlice(harnessObj.Object, "spec", "workload", "command")
		Expect(command).To(Equal([]string{kagent.BridgeCommand}))
		args, _, _ := unstructured.NestedStringSlice(harnessObj.Object, "spec", "workload", "args")
		Expect(args).To(Equal([]string{"--", "/harness-echo", "-v"}))
		env, _, _ := unstructured.NestedSlice(harnessObj.Object, "spec", "env")
		Expect(env).To(ContainElement(map[string]any{"name": "ECHO_DEBUG", "value": "1"}))
		_, template := get(kagent.V1alpha3.AgentTemplateGVK(), ma.Namespace, kagent.AgentTemplateName(ma))
		Expect(template).NotTo(HaveOccurred(), "the template carries the model and tools kagent hands the bridge")

		tagged := newTestManagedAgent("v1-custom-tag-" + randSuffix())
		tagged.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "localhost:5001/harness-echo:dev", Command: []string{"/harness-echo"}}
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tagged) })
		outcome, err = r.Reconcile(ctx, tagged)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("KagentBYOHarnessInvalid"))
		Expect(outcome.Message).To(ContainSubstring("pinned by digest"))

		Expect(r.Teardown(ctx, ma)).To(Succeed())
		_, err = get(kagent.V1alpha3.HarnessGVK(), ma.Namespace, kagent.HarnessName(ma))
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a class-type agent's Harness is torn down too")

		plain := newTestManagedAgent("v1-misconfigured-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, plain) })
		outcome, err = newReconciler(KagentOptions{API: kagent.V1alpha3}).Reconcile(ctx, plain)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("KagentV1alpha3Misconfigured"))
		Expect(outcome.Message).To(ContainSubstring("KAGENT_ADK_IMAGE"))
	})
})

var _ = Describe("KagentModelReconciler (kagent v1alpha3)", func() {
	It("renders the ModelConfig at v1alpha3 with the same spec", func() {
		ma := newTestManagedAgent("v1-model-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := &KagentModelReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), KagentAPI: kagent.V1alpha3}
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("ModelConfigNotAccepted"))
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(kagent.V1alpha3.ModelConfigGVK())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, live)).To(Succeed())
		Expect(live.GetAPIVersion()).To(Equal("api.kagent.dev/v1alpha3"))
		provider, _, _ := unstructured.NestedString(live.Object, "spec", "provider")
		Expect(provider).To(Equal("Anthropic"))
		Expect(r.Teardown(ctx, ma)).To(Succeed())
	})
})
