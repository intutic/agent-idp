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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

var _ = Describe("GatewayReconciler", func() {
	var r *GatewayReconciler

	BeforeEach(func() {
		r = &GatewayReconciler{Kagent: KagentOptions{API: kagent.V1alpha3},
			Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			GatewayName: "agentidp-gateway", GatewayNamespace: testDefaultNamespace,
		}
	})

	It("reports NotRequested when GatewayName is empty (facet disabled)", func() {
		r.GatewayName = ""
		ma := newTestManagedAgent("gateway-disabled-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("GatewayDisabled"))
	})

	It("reports Unknown/WaitingForHarnessEndpoint before the sandbox facet has resolved an endpoint", func() {
		ma := newTestManagedAgent("gateway-waiting-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessEchoImage}
		ma.Spec.Sandbox.Enabled = ptr.To(true)

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionUnknown))
		Expect(outcome.Reason).To(Equal("WaitingForHarnessEndpoint"))
	})

	It("provisions AgentgatewayBackend+HTTPRoute for a kagent agent through the session router, which bridges to its sessions", func() {
		ma := newTestManagedAgent("gateway-kagent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SessionRouterNotConfigured"), "a kagent agent is reached only through the router's bridge")

		r.SessionRouterHost, r.SessionRouterPort = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local", 8080
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		// No real agentgateway control plane in envtest, so the HTTPRoute never actually
		// gets Accepted — this facet reports that honestly rather than claiming success.
		Expect(outcome.Status).To(Equal(metav1.ConditionUnknown))
		Expect(outcome.Reason).To(Equal("RouteNotAccepted"))
		Expect(outcome.RequeueAfter).NotTo(BeZero())

		// The gateway URL is set regardless — see GatewayReconciler.Reconcile's doc.
		Expect(ma.Status.Endpoint).To(Equal(gateway.Endpoint("agentidp-gateway", testDefaultNamespace, ma.Namespace, ma.Name)))
		Expect(backendHost(ma)).To(Equal("agentidp-gateway-extproc.agentidp-system.svc.cluster.local"))
		Expect(routeRewrite(ma)).To(Equal("/"), "the router bridges a kagent agent's sessions; only a translated upstream gets the agent path")
	})

	It("routes a sandboxed agent through the router's agent path, and straight to its sandbox only without a router when it speaks both A2A versions", func() {
		for _, tc := range []struct {
			versions []string
			noRouter bool
			router   bool
		}{{[]string{"0.3"}, false, true}, {[]string{"1.0"}, false, true}, {nil, false, true}, {[]string{"0.3", "1.0"}, false, true},
			{nil, true, false}, {[]string{"0.3", "1.0"}, true, false}} {
			r.SessionRouterHost, r.SessionRouterPort = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local", 8080
			if tc.noRouter {
				r.SessionRouterHost, r.SessionRouterPort = "", 0
			}
			class := &platformv1beta1.HarnessClass{
				ObjectMeta: metav1.ObjectMeta{Name: "versioned-" + randSuffix()},
				Spec: platformv1beta1.HarnessClassSpec{
					Image:        platformv1beta1.HarnessClassImage{Repository: "ghcr.io/x/legacy", Tag: "1"},
					Capabilities: platformv1beta1.HarnessClassCapabilities{A2AVersions: tc.versions},
				},
			}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			ma := newTestManagedAgent("gateway-class-" + randSuffix())
			ma.Spec.Harness.Type = class.Name
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
			ma.Status.Endpoint = "http://legacy-headless.default.svc.cluster.local:8080/v1/tasks"
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

			_, err := r.Reconcile(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			if tc.router {
				Expect(backendHost(ma)).To(Equal(r.SessionRouterHost), "versions %v", tc.versions)
				Expect(routeRewrite(ma)).To(Equal(sessionrouter.AgentPath(ma.Namespace, ma.Name)))
			} else {
				Expect(backendHost(ma)).To(Equal("legacy-headless.default.svc.cluster.local"), "versions %v", tc.versions)
				Expect(routeRewrite(ma)).To(Equal("/"))
			}
		}
	})

	It("resolves a sandboxed agent's backend host from its own status.Endpoint rather than kagent's per-agent Service convention", func() {
		ma := newTestManagedAgent("gateway-sandbox-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Status.Endpoint = "http://gateway-sandbox-headless.default.svc.cluster.local:8080/v1/tasks"
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.BackendName(ma.Name)}, backend)).To(Succeed())
		host, _, _ := unstructured.NestedString(backend.Object, "spec", "a2a", "host")
		Expect(host).To(Equal("gateway-sandbox-headless.default.svc.cluster.local"))
	})

	It("routes a kagent v1alpha3 agent through the session router (no per-agent Service exists there)", func() {
		ma := newTestManagedAgent("gateway-kagent-v1-" + randSuffix())
		ma.Status.Endpoint = "grpc://kagent-controller.kagent.svc.cluster.local:8083"
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r.Kagent = KagentOptions{API: kagent.V1alpha3}
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SessionRouterNotConfigured"))

		r.SessionRouterHost, r.SessionRouterPort = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local", 8080
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.BackendName(ma.Name)}, backend)).To(Succeed())
		host, _, _ := unstructured.NestedString(backend.Object, "spec", "a2a", "host")
		Expect(host).To(Equal("agentidp-gateway-extproc.agentidp-system.svc.cluster.local"))
		Expect(ma.Status.Endpoint).To(Equal(gateway.Endpoint("agentidp-gateway", testDefaultNamespace, ma.Namespace, ma.Name)),
			"the gateway URL again: AgentCard and ARC-3 keep working")
	})

	It("points a sandbox.scope=session agent's backend at the session router, or reports it missing (M5b)", func() {
		ma := newTestManagedAgent("gateway-session-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession}
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SessionRouterNotConfigured"))

		r.SessionRouterHost, r.SessionRouterPort = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local", 8080
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.BackendName(ma.Name)}, backend)).To(Succeed())
		host, _, _ := unstructured.NestedString(backend.Object, "spec", "a2a", "host")
		port, _, _ := unstructured.NestedInt64(backend.Object, "spec", "a2a", "port")
		Expect(host).To(Equal("agentidp-gateway-extproc.agentidp-system.svc.cluster.local"))
		Expect(port).To(Equal(int64(8080)))
		Expect(ma.Status.Endpoint).To(Equal(gateway.Endpoint("agentidp-gateway", testDefaultNamespace, ma.Namespace, ma.Name)))
	})

	It("owns the AgentgatewayBackend/HTTPRoute it creates, so they're garbage-collected with the ManagedAgent", func() {
		ma := newTestManagedAgent("gateway-owned-" + randSuffix())
		ma.Status.Endpoint = "http://kagent-controller.kagent.svc.cluster.local:8083/api/a2a/default/" + ma.Name
		r.SessionRouterHost, r.SessionRouterPort = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local", 8080

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		backend := &unstructured.Unstructured{}
		backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.BackendName(ma.Name)}, backend)).To(Succeed())

		owners := backend.GetOwnerReferences()
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].Name).To(Equal(ma.Name))
		Expect(owners[0].Kind).To(Equal("ManagedAgent"))

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
	})
})

// backendHost is the host ma's AgentgatewayBackend points at.
func backendHost(ma *platformv1beta1.ManagedAgent) string {
	backend := &unstructured.Unstructured{}
	backend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.BackendName(ma.Name)}, backend)).To(Succeed())
	host, _, _ := unstructured.NestedString(backend.Object, "spec", "a2a", "host")
	return host
}

// routeRewrite is the path ma's HTTPRoute rewrites its /a2a/<ns>/<name> prefix to.
func routeRewrite(ma *platformv1beta1.ManagedAgent) string {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(gateway.HTTPRouteGVK)
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: gateway.RouteName(ma.Name)}, route)).To(Succeed())
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	filters, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), "filters")
	to, _, _ := unstructured.NestedString(filters[0].(map[string]any), "urlRewrite", "path", "replacePrefixMatch")
	return to
}
