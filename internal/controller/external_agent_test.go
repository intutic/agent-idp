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
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/kagent"
)

var _ = Describe("External agents", func() {
	newNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "external-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	secret := func(ns, name string, data map[string]string) {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, StringData: data}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
	}
	externalAgent := func(ns, url string, mutate func(*platformv1beta1.ManagedAgent)) *platformv1beta1.ManagedAgent {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{
				Type: platformv1beta1.HarnessTypeExternal,
				External: &platformv1beta1.ExternalHarness{
					URL:  url,
					Auth: &platformv1beta1.ExternalAuth{BearerTokenSecretRef: &platformv1beta1.SecretKeyRef{Name: "remote-token", Key: "token"}},
					TLS:  &platformv1beta1.ExternalTLS{CASecretRef: &platformv1beta1.LocalSecretRef{Name: "remote-ca"}},
				},
			}},
		}
		if mutate != nil {
			mutate(ma)
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		return ma
	}
	gatewayFacet := func() *GatewayReconciler {
		return &GatewayReconciler{Kagent: KagentOptions{API: kagent.V1alpha3}, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system"}
	}
	liveRoute := func(ma *platformv1beta1.ManagedAgent, name string) *unstructured.Unstructured {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gateway.HTTPRouteGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: name}, route)).To(Succeed())
		return route
	}

	It("is admitted without a model, and never with a sandbox, tools, an image, or a change of type", func() {
		ns := newNamespace()
		ma := externalAgent(ns, "https://remote.partner.example/a2a", nil)

		ma.Spec.Harness.Type = platformv1beta1.HarnessTypeCustom
		ma.Spec.Harness.Image = "ghcr.io/x/y:1"
		ma.Spec.Harness.External = nil
		ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}
		err := k8sClient.Update(ctx, ma)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cannot become, or stop being, External"))

		for name, mutate := range map[string]func(*platformv1beta1.ManagedAgent){
			"model is required, except for an External harness": func(m *platformv1beta1.ManagedAgent) {
				m.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/x/y:1"}
			},
			"cannot be sandboxed": func(m *platformv1beta1.ManagedAgent) { m.Spec.Sandbox.Enabled = ptr.To(true) },
			"calls its own tools": func(m *platformv1beta1.ManagedAgent) {
				m.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "t", Kind: "Service", URL: "http://t"}}
			},
			"image, systemMessage, command, args, env and turnTimeoutSeconds do not apply": func(m *platformv1beta1.ManagedAgent) { m.Spec.Harness.SystemMessage = "hi" },
			"env and turnTimeoutSeconds do not apply":                                      func(m *platformv1beta1.ManagedAgent) { m.Spec.Harness.TurnTimeoutSeconds = ptr.To(int32(60)) },
			"set exactly when harness.type is External": func(m *platformv1beta1.ManagedAgent) {
				m.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/x/y:1",
					External: &platformv1beta1.ExternalHarness{URL: "https://remote/"}}
				m.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}
			},
			"spec.harness.external.url": func(m *platformv1beta1.ManagedAgent) { m.Spec.Harness.External.URL = "http://plain.example/" },
		} {
			bad := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "bad-" + randSuffix(), Namespace: ns},
				Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeExternal,
					External: &platformv1beta1.ExternalHarness{URL: "https://remote/"}}}}
			mutate(bad)
			err := k8sClient.Create(ctx, bad)
			Expect(err).To(HaveOccurred(), name)
			Expect(err.Error()).To(ContainSubstring(name))
		}
	})

	It("runs nothing: the platform facets stand aside, and the agent's own URL is the harness endpoint", func() {
		ns := newNamespace()
		ma := externalAgent(ns, "https://remote.partner.example/a2a", nil)
		harnessOutcome, err := (&KagentHarnessReconciler{Client: k8sClient, Kagent: KagentOptions{API: kagent.V1alpha3}}).Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(harnessOutcome.Reason).To(Equal(reasonExternalHarness))
		Expect(ma.Status.Endpoint).To(Equal("https://remote.partner.example/a2a"))
		for name, o := range map[string]func() (string, error){
			"sandbox": func() (string, error) {
				o, err := (&SandboxReconciler{Client: k8sClient}).Reconcile(ctx, ma)
				return o.Reason, err
			},
			"network": func() (string, error) {
				o, err := (&NetworkReconciler{Client: k8sClient}).Reconcile(ctx, ma)
				return o.Reason, err
			},
			"model": func() (string, error) {
				o, err := (&KagentModelReconciler{Client: k8sClient}).Reconcile(ctx, ma)
				return o.Reason, err
			},
		} {
			reason, err := o()
			Expect(err).NotTo(HaveOccurred(), name)
			Expect(reason).To(Or(Equal(reasonExternalHarness), Equal("ExternalHarnessBringsItsModel")), name)
		}
		Expect(ma.Status.ModelAccess).To(BeNil())

		// The gateway is its only path: Ready waits for it, as it does not for an agent the platform runs.
		ready := []metav1.Condition{}
		for _, t := range subConditionTypes {
			meta.SetStatusCondition(&ready, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Ok"})
		}
		ma.Status.Conditions = ready
		Expect(allSubConditionsReady(ma)).To(BeFalse())
		meta.SetStatusCondition(&ma.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionGatewayReady, Status: metav1.ConditionFalse, Reason: "ResidencyDenied"})
		Expect(anySubConditionFailed(ma)).To(BeTrue())
		platformRun := newTestManagedAgent("platform-run-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, platformRun) })
		platformRun.Status.Conditions = ready
		Expect(allSubConditionsReady(platformRun)).To(BeTrue())
	})

	It("with no url is a client of the platform's models only: a key, no route, no card, and Ready without the gateway", func() {
		ns := newNamespace()
		model := platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "mockllm"}
		noModel := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "nothing", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeExternal,
				External: &platformv1beta1.ExternalHarness{}}}}
		Expect(k8sClient.Create(ctx, noModel)).To(Succeed(), "the CRD admits it; the webhook (its own tests) refuses one without a model")

		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "puter", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{Model: model,
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeExternal, External: &platformv1beta1.ExternalHarness{}}}}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		Expect(isModelClient(ma)).To(BeTrue())

		o, err := gatewayFacet().Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Reason).To(Equal(reasonModelClient), "no route to front")
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gateway.HTTPRouteGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "puter"}, route)).NotTo(Succeed())

		ma.Spec.Guardrails.PolicyRef = "default-guardrails" // the default, which this namespace lacks
		o, err = (&GuardrailReconciler{Client: k8sClient}).Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Reason).To(Equal(reasonModelClient), "no requests or replies at the gateway for a policy to apply to")
		Expect(o.Status).To(Equal(metav1.ConditionTrue))

		harnessOutcome, err := (&KagentHarnessReconciler{Client: k8sClient, Kagent: KagentOptions{API: kagent.V1alpha3}}).Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(harnessOutcome.Reason).To(Equal(reasonExternalHarness))
		Expect(ma.Status.Endpoint).To(BeEmpty())

		ready := []metav1.Condition{}
		for _, t := range subConditionTypes {
			meta.SetStatusCondition(&ready, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Ok"})
		}
		ma.Status.Conditions = ready
		Expect(allSubConditionsReady(ma)).To(BeTrue(), "Ready does not wait for a route it does not have")

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "puter"}, ma)).To(Succeed())
		ma.Spec.Harness.External.URL = "https://puter.example/a2a"
		Expect(k8sClient.Update(ctx, ma)).To(MatchError(ContainSubstring("url can be neither added nor removed")))
	})

	It("fronts the agent's URL with its TLS and credential, and forwards nothing while its residency forbids it", func() {
		ns := newNamespace()
		r := gatewayFacet()
		ma := externalAgent(ns, "https://Remote.Partner.example:9443/agents/helper", nil)

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ExternalSecretNotFound"))
		Expect(outcome.Message).To(ContainSubstring("tls.caSecretRef"))

		secret(ns, "remote-ca", map[string]string{"ca.crt": "-----BEGIN CERTIFICATE-----"})
		secret(ns, "remote-token", map[string]string{"token": "s3cret"})
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		// No agentgateway control plane in envtest: nothing accepts the backend.
		Expect(outcome.Reason).To(Equal("BackendNotAccepted"))
		Expect(ma.Status.Endpoint).To(Equal(gateway.Endpoint("agentidp-gateway", "agentidp-system", ns, "remote")))

		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: gateway.BackendName("remote")}, backend)).To(Succeed())
		spec, _, _ := unstructured.NestedMap(backend.Object, "spec")
		Expect(spec["a2a"]).To(Equal(map[string]any{"host": "remote.partner.example", "port": int64(9443)}))
		policies := spec["policies"].(map[string]any)
		Expect(policies["tls"]).To(And(HaveKeyWithValue("sni", "remote.partner.example"),
			HaveKeyWithValue("caCertificateRefs", []any{map[string]any{"kind": "Secret", "name": "remote-ca"}})))
		Expect(policies["auth"]).To(Equal(map[string]any{"secretRef": map[string]any{"name": "remote-token", "key": "token"}}))
		route := liveRoute(ma, gateway.RouteName("remote"))
		rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
		rewrite := rules[0].(map[string]any)["filters"].([]any)[0].(map[string]any)["urlRewrite"].(map[string]any)
		Expect(rewrite["hostname"]).To(Equal("remote.partner.example"))
		Expect(rewrite["path"]).To(HaveKeyWithValue("replacePrefixMatch", "/agents/helper/"))
		Expect(rules[0].(map[string]any)).To(HaveKey("backendRefs"))

		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "eu-" + randSuffix()}, Spec: platformv1beta1.TenantSpec{Residency: "EU"}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		ma.Spec.TenantRef = tenant.Name
		ma.Spec.Harness.External.Residency = "US"
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal(reasonResidencyDenied))
		rules, _, _ = unstructured.NestedSlice(liveRoute(ma, gateway.RouteName("remote")).Object, "spec", "rules")
		Expect(rules[0].(map[string]any)).NotTo(HaveKey("backendRefs"), "a residency the tenant forbids is never routed")
	})

	It("reads the agent's own card over its TLS and credential, keeping the last good one when a read fails", func() {
		var auth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			auth = req.Header.Get("Authorization")
			if req.URL.Path != "/a2a/.well-known/agent-card.json" {
				http.NotFound(w, req)
				return
			}
			_, _ = w.Write([]byte(`{"name":"remote","description":"Answers questions","url":"https://remote/a2a/","protocolVersion":"0.3.0",
				"capabilities":{"streaming":true},"skills":[{"id":"answer","name":"Answer","tags":["qa"]}]}`))
		}))
		DeferCleanup(srv.Close)
		ns := newNamespace()
		secret(ns, "remote-ca", map[string]string{"ca.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))})
		secret(ns, "remote-token", map[string]string{"token": "s3cret\n"})
		ma := externalAgent(ns, srv.URL+"/a2a", func(m *platformv1beta1.ManagedAgent) { m.Spec.Harness.External.TLS.SNI = "example.com" })
		Expect(k8sClient.Create(ctx, &platformv1beta1.AgentCard{ObjectMeta: metav1.ObjectMeta{Name: ma.Name, Namespace: ns},
			Spec: platformv1beta1.AgentCardSpec{AgentRef: ma.Name}})).To(Succeed())

		now := time.Now()
		r := &AgentCardReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now }}
		key := types.NamespacedName{Namespace: ns, Name: ma.Name}
		reconcileCard := func() *platformv1beta1.AgentCard {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			card := &platformv1beta1.AgentCard{}
			Expect(k8sClient.Get(ctx, key, card)).To(Succeed())
			return card
		}
		card := reconcileCard()
		Expect(meta.FindStatusCondition(card.Status.Conditions, conditionRemoteCardFetched)).To(HaveField("Reason", reasonRemoteCardFetched))
		Expect(auth).To(Equal("Bearer s3cret"), "the operator reads the card as the gateway calls the agent")
		Expect(card.Status.Remote).NotTo(BeNil())
		Expect(card.Status.Remote.Skills).To(Equal([]platformv1beta1.AgentCardSkill{{ID: "answer", Name: "Answer", Tags: []string{"qa"}}}))
		Expect(card.Status.Remote.ProtocolVersions).To(Equal([]string{"0.3"}))
		Expect(card.Status.PermissionsSummary.Sandboxed).To(BeFalse())
		Expect(card.Status.RiskFactors).To(ContainElement("runs off the platform (+15)"))

		// Fresh: no second read within the refresh interval.
		auth = ""
		reconcileCard()
		Expect(auth).To(BeEmpty())

		// Stale, and the agent stops answering: the last card stands, and the condition says why.
		now = now.Add(remoteCardRefreshInterval + time.Minute)
		srv.Close()
		card = reconcileCard()
		cond := meta.FindStatusCondition(card.Status.Conditions, conditionRemoteCardFetched)
		Expect(cond).To(HaveField("Status", metav1.ConditionFalse))
		Expect(strings.Contains(cond.Message, ".well-known/agent-card.json")).To(BeTrue(), cond.Message)
		Expect(card.Status.Remote.Skills).To(HaveLen(1))
	})
})
