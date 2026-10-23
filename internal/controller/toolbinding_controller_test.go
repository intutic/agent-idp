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
	"net/http"
	"net/http/httptest"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/kagent"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// newTestManagedAgent creates a minimal valid ManagedAgent (Declarative/ExternalAPI, the
// same shape as test/fixtures/valid/managedagent-externalapi.yaml) under name in the
// default namespace, returning it after creation.
func newTestManagedAgent(name string) *platformv1beta1.ManagedAgent {
	ma := &platformv1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: platformv1beta1.ManagedAgentSpec{
			Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
			Model: platformv1beta1.ModelSpec{
				Backend:  platformv1beta1.ModelBackendExternalAPI,
				Provider: "anthropic",
				Model:    "claude-sonnet",
			},
		},
	}
	Expect(k8sClient.Create(ctx, ma)).To(Succeed())
	return ma
}

// newTestRemoteMCPServer pre-creates a kagent RemoteMCPServer object in namespace ns —
// ToolBindingReconciler never provisions one itself (see toolbinding_controller.go's type
// doc: the CRD requires url+description, which ToolBindingSpec doesn't carry), so every
// test that exercises the RemoteMCPServer path needs one to already exist, matching how a
// real cluster would have one created by an admin or a future MCP-catalog milestone.
func newTestRemoteMCPServer(ns, name string) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(kagent.V1alpha3.RemoteMCPServerGVK())
	u.SetName(name)
	u.SetNamespace(ns)
	Expect(unstructured.SetNestedMap(u.Object, map[string]any{
		"description": "test double",
		"url":         "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp",
	}, "spec")).To(Succeed())
	Expect(k8sClient.Create(ctx, u)).To(Succeed())
}

var _ = Describe("ToolBindingReconciler", func() {
	It("resolves credentials and patches an existing RemoteMCPServer's headersFrom", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		toolName := "tb-tool-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)
		newTestRemoteMCPServer("default", toolName)

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tb-cred-source-" + suffix, Namespace: "default"},
			Data:       map[string][]byte{kagent.RemoteMCPServerCredentialKey: []byte("s3cr3t-token")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: toolName},
				CredentialSource: "secret",
				SecretRef:        secret.Name,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}

		// First pass adds the finalizer and requeues; second pass does the real work —
		// same two-pass shape as every other reconciler's finalizer-add-then-work test.
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(platformv1beta1.Finalizer))
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingBound)).To(BeTrue())
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingCredentialReady)).To(BeTrue())
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		Expect(got.Status.CredentialSecret).To(Equal(credentialSecretName(got)))
		Expect(got.Status.ChildResources).To(HaveLen(3), "the projected Secret, its Bearer header Secret and the RemoteMCPServer")

		projected := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: got.Status.CredentialSecret}, projected)).To(Succeed())
		Expect(projected.Data[kagent.RemoteMCPServerCredentialKey]).To(Equal([]byte("s3cr3t-token")))
		Expect(projected.OwnerReferences).To(HaveLen(1))
		Expect(projected.OwnerReferences[0].Name).To(Equal(bindingName))

		liveTool := &unstructured.Unstructured{}
		liveTool.SetGroupVersionKind(kagent.V1alpha3.RemoteMCPServerGVK())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: toolName}, liveTool)).To(Succeed())
		headersFrom, found, err := unstructured.NestedSlice(liveTool.Object, "spec", "headersFrom")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(headersFrom).To(HaveLen(1))
		header := headersFrom[0].(map[string]any)
		Expect(header["name"]).To(Equal(kagent.RemoteMCPServerHeaderName))
		valueFrom := header["valueFrom"].(map[string]any)
		Expect(valueFrom["name"]).To(Equal(got.Status.CredentialSecret + "-header"))
		Expect(valueFrom["key"]).To(Equal(kagent.RemoteMCPServerAuthorizationKey))
		headerSecret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: got.Status.CredentialSecret + "-header"}, headerSecret)).To(Succeed())
		Expect(string(headerSecret.Data[kagent.RemoteMCPServerAuthorizationKey])).To(Equal("Bearer s3cr3t-token"),
			"kagent copies the value into the header verbatim, so the Secret holds the whole header")
		Expect(headerSecret.OwnerReferences).To(HaveLen(1))
		// Adopting a pre-existing object must not steal ownership of fields this
		// controller doesn't manage — url/description must survive untouched.
		liveURL, _, _ := unstructured.NestedString(liveTool.Object, "spec", "url")
		Expect(liveURL).To(Equal("http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"))

		// Teardown: deleting the binding must not error, and its finalizer must clear.
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1beta1.ToolBinding{})).To(HaveOccurred())
	})

	It("binds a UTCP provider by fetching and validating its manual, and reports an invalid one", func() {
		suffix := randSuffix()
		agentName := "utcp-agent-" + suffix
		newTestManagedAgent(agentName)
		manual := `{"utcp_version":"1.0","manual_version":"1.0.0","tools":[{"name":"echo","description":"Echoes",` +
			`"tool_call_template":{"call_template_type":"http","url":"http://mock-utcp:8080/echo","http_method":"POST"}}]}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/utcp" {
				_, _ = w.Write([]byte(manual))
				return
			}
			_, _ = w.Write([]byte(`{"utcp_version":"1.0","tools":[]}`))
		}))
		DeferCleanup(srv.Close)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "utcp-cred-source-" + suffix, Namespace: "default"},
			Data:       map[string][]byte{kagent.RemoteMCPServerCredentialKey: []byte("utcp-token")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "utcp-binding-" + suffix, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: platformv1beta1.ToolKindUTCP, Name: "echo-provider"},
				UTCP:             &platformv1beta1.ToolBindingUTCP{ManualURL: srv.URL + "/utcp"},
				CredentialSource: "secret",
				SecretRef:        secret.Name,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme(), HTTPClient: srv.Client()}
		key := types.NamespacedName{Namespace: "default", Name: tb.Name}
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionReason(got.Status.Conditions, conditionToolBindingBound)).To(Equal("ManualFetched"))
		Expect(got.Status.Tools).To(Equal([]string{"echo"}))
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingCredentialReady)).To(BeTrue(), "the token is brokered like any Service tool's")
		Expect(got.Status.ChildResources).To(HaveLen(1), "no RemoteMCPServer to patch")

		By("a manual that declares no tools is refused, and the recorded tools are cleared")
		Expect(k8sClient.Get(ctx, key, tb)).To(Succeed())
		tb.Spec.UTCP.ManualURL = srv.URL + "/empty"
		Expect(k8sClient.Update(ctx, tb)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionStatus(got.Status.Conditions, conditionToolBindingBound)).To(Equal(metav1.ConditionFalse))
		Expect(conditionReason(got.Status.Conditions, conditionToolBindingBound)).To(Equal("ManualInvalid"))
		Expect(got.Status.Tools).To(BeEmpty())
	})

	It("rejects toolRef.kind UTCP without utcp.manualURL at admission (CEL)", func() {
		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "utcp-no-manual-" + randSuffix(), Namespace: "default"},
			Spec:       platformv1beta1.ToolBindingSpec{AgentRef: "any", ToolRef: platformv1beta1.ToolBindingToolRef{Kind: platformv1beta1.ToolKindUTCP, Name: "p"}},
		}
		err := k8sClient.Create(ctx, tb)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("utcp.manualURL is required"))
	})

	It("reports CredentialReady=False/SecretMissing when spec.secretRef doesn't exist", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		toolName := "tb-tool-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)
		newTestRemoteMCPServer("default", toolName)

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: toolName},
				CredentialSource: "secret",
				SecretRef:        "does-not-exist-" + suffix,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingBound)).To(BeTrue())
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("SecretMissing"))
	})

	It("reports CredentialReady=False/GatewayNotConfigured for credentialSource=spiffe without a gateway", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "Service", Name: "some-service-" + suffix},
				CredentialSource: "spiffe",
				Spiffe: &platformv1beta1.ToolBindingSpiffe{
					URL:      "https://tool.default.svc.cluster.local:8443/mcp",
					ServerID: "spiffe://agentidp.dev/ns/default/sa/tool",
				},
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("GatewayNotConfigured"))
	})

	It("rejects credentialSource=spiffe without spec.spiffe at admission (CEL)", func() {
		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "tb-no-spiffe-" + randSuffix(), Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         "a",
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "Service", Name: "s"},
				CredentialSource: "spiffe",
			},
		}
		err := k8sClient.Create(ctx, tb)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spiffe is required when credentialSource is spiffe"))
	})

	It("switches a secret-brokered RemoteMCPServer tool to SPIFFE gateway routing with zero Secrets", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		toolName := "tb-tool-" + suffix
		bindingName := "tb-binding-" + suffix
		const serverID = "spiffe://agentidp.dev/ns/agentidp-system/sa/memory-mcp"

		newTestManagedAgent(agentName)
		newTestRemoteMCPServer("default", toolName)
		source := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tb-cred-source-" + suffix, Namespace: "default"},
			Data:       map[string][]byte{kagent.RemoteMCPServerCredentialKey: []byte("s3cr3t-token")},
		}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: toolName},
				CredentialSource: "secret",
				SecretRef:        source.Name,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme(),
			GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system"}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		reconcileOnce := func() {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileOnce()
		reconcileOnce()
		projectedKey := types.NamespacedName{Namespace: "default", Name: "tb-" + bindingName + "-cred"}
		Expect(k8sClient.Get(ctx, projectedKey, &corev1.Secret{})).To(Succeed())

		// Switch to spiffe.
		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		got.Spec.CredentialSource = "spiffe"
		got.Spec.SecretRef = ""
		got.Spec.Spiffe = &platformv1beta1.ToolBindingSpiffe{
			URL:      "https://memory-mcp.agentidp-system.svc.cluster.local:8443/mcp/default/notes",
			ServerID: serverID,
		}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		reconcileOnce()

		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		wantEndpoint := "http://agentidp-gateway.agentidp-system.svc.cluster.local/tools/default/" + bindingName
		Expect(got.Status.Endpoint).To(Equal(wantEndpoint))
		Expect(got.Status.CredentialSecret).To(BeEmpty())
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		// No agentgateway controller in envtest: nothing has accepted the route or attached
		// the policy yet, so the binding must not claim readiness.
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal("GatewayPending"))

		// Zero Secrets: the previously projected credential is gone.
		err := k8sClient.Get(ctx, projectedKey, &corev1.Secret{})
		Expect(err).To(HaveOccurred())

		// The three gateway objects exist, owned by the binding, with the SPIFFE TLS policy.
		objName := types.NamespacedName{Namespace: "default", Name: "tb-" + bindingName + "-spiffe"}
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(gateway.AgentgatewayPolicyGVK)
		Expect(k8sClient.Get(ctx, objName, policy)).To(Succeed())
		Expect(policy.GetOwnerReferences()).To(HaveLen(1))
		Expect(policy.GetOwnerReferences()[0].Name).To(Equal(bindingName))
		certSource, _, _ := unstructured.NestedString(policy.Object, "spec", "backend", "tls", "certificateSource")
		Expect(certSource).To(Equal("SPIFFE"))
		sans, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "backend", "tls", "verifySubjectAltNames")
		Expect(sans).To(Equal([]string{serverID}))
		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, objName, backend)).To(Succeed())
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gateway.HTTPRouteGVK)
		Expect(k8sClient.Get(ctx, objName, route)).To(Succeed())

		// The RemoteMCPServer now points at the gateway; headersFrom (this binding's old
		// field) is gone; description (the creator's field) survives.
		liveTool := &unstructured.Unstructured{}
		liveTool.SetGroupVersionKind(kagent.V1alpha3.RemoteMCPServerGVK())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: toolName}, liveTool)).To(Succeed())
		liveURL, _, _ := unstructured.NestedString(liveTool.Object, "spec", "url")
		Expect(liveURL).To(Equal(wantEndpoint))
		_, found, _ := unstructured.NestedSlice(liveTool.Object, "spec", "headersFrom")
		Expect(found).To(BeFalse())
		description, _, _ := unstructured.NestedString(liveTool.Object, "spec", "description")
		Expect(description).To(Equal("test double"))

		// Simulate agentgateway accepting the route and attaching the policy.
		accepted := map[string]any{"type": "Accepted", "status": "True", "reason": "Accepted", "message": "",
			"lastTransitionTime": "2026-09-17T00:00:00Z"}
		attached := map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "message": "",
			"lastTransitionTime": "2026-09-17T00:00:00Z"}
		ancestorRef := map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "agentidp-gateway", "namespace": "agentidp-system"}
		Expect(unstructured.SetNestedSlice(route.Object, []any{map[string]any{
			"parentRef":      map[string]any{"name": "agentidp-gateway", "namespace": "agentidp-system"},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{accepted},
		}}, "status", "parents")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
		Expect(unstructured.SetNestedSlice(policy.Object, []any{map[string]any{
			"ancestorRef":    ancestorRef,
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{accepted, attached},
		}}, "status", "ancestors")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())

		reconcileOnce()
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		cond = findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("SpiffeRouted"))
		Expect(got.Status.ChildResources).To(HaveLen(4))
	})

	It("reports CredentialReady=False/ExternalRefMissing when credentialSource=external and spec.externalRef is nil", func() {
		// This is the ONE credentialSource=external branch envtest can exercise: it never
		// touches the API server at all, so it doesn't need external-secrets.io's CRDs
		// registered. Every other external branch (creating the ExternalSecret, waiting for
		// ESO to materialize its target Secret) genuinely requires those CRDs live — the
		// same "no vendored CRDs, no envtest surface" boundary M13's own MCPServer-kind path
		// already established (see newTestRemoteMCPServer's neighboring doc and
		// test/crds/external/README.md) — so the rest of credentialSource=external is
		// covered live, by the M17 e2e gate, not here.
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1beta1.ToolBindingToolRef{Kind: "Service", Name: "some-service-" + suffix},
				CredentialSource: "external",
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ExternalRefMissing"))
	})

	It("reports Bound=False/AgentNotFound when spec.agentRef doesn't resolve", func() {
		suffix := randSuffix()
		bindingName := "tb-binding-" + suffix

		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1beta1.ToolBindingSpec{
				AgentRef: "does-not-exist-" + suffix,
				ToolRef:  platformv1beta1.ToolBindingToolRef{Kind: "Service", Name: "irrelevant"},
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		cond := findCondition(got.Status.Conditions, conditionToolBindingBound)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("AgentNotFound"))
	})
})

// findCondition returns the named condition or nil — a small local helper mirroring
// meta.FindStatusCondition's shape without importing k8s.io/apimachinery/pkg/api/meta here,
// since this file already imports metav1 directly for the Condition type comparisons above.
func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
