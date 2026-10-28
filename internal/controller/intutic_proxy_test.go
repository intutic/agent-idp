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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

func TestIntuticProxyProblem(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	class := func(name, api string) *platformv1beta1.HarnessClass {
		return &platformv1beta1.HarnessClass{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.HarnessClassSpec{Capabilities: platformv1beta1.HarnessClassCapabilities{ModelAPI: api}}}
	}
	sops := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "sops"},
		Data: map[string]string{"holds.md": "---\nreview_before: action:deploy\nrequires_before: action:run_tests[ok] -> action:deploy\n---\ndeny_tools: in the body\n"}}
	proxyKeys := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "deny"},
		Data: map[string]string{"deny.md": "---\ndeny_tools: reverse\nmax_calls: reverse <= 1\nrequires_before: a -> b\n---\n"}}
	gateKeys := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "gate-keys"},
		Data: map[string]string{"g.md": "---\ndeny_tools: reverse\nhook_rule: {\"id\":\"r\",\"tools\":[\"Bash\"],\"argContains\":[\"x\"]}\n---\n"}}
	gated, gatedChat := class("gated", "gemini"), class("gated-chat", "")
	gated.Spec.Capabilities.ToolGates, gatedChat.Spec.Capabilities.ToolGates = true, true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sops, proxyKeys, gateKeys, gated, gatedChat,
		class("chat", ""), class("messages", "anthropic"), class("responses", "responses"), class("gemini", "gemini")).Build()
	guardrails.Register(intuticshim.IntuticProxyProviderName, func() guardrails.Provider {
		return &intuticshim.IntuticProxy{GatesImage: "ghcr.io/intutic/intutic-gates:dev"}
	})
	policy := func(provider, sopsRef string) *platformv1beta1.GuardrailPolicy {
		gp := &platformv1beta1.GuardrailPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "p"},
			Spec: platformv1beta1.GuardrailPolicySpec{Provider: provider}}
		if sopsRef != "" {
			gp.Spec.Intutic = &platformv1beta1.GuardrailIntuticSpec{SOPsConfigMapRef: sopsRef}
		}
		return gp
	}
	withGates := func(gp *platformv1beta1.GuardrailPolicy) *platformv1beta1.GuardrailPolicy {
		if gp.Spec.Intutic == nil {
			gp.Spec.Intutic = &platformv1beta1.GuardrailIntuticSpec{}
		}
		gp.Spec.Intutic.ToolGates = true
		return gp
	}
	agent := func(typ, model string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: typ},
				Model: platformv1beta1.ModelSpec{Model: model}, Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}}}
	}
	vendor := func(typ string) *platformv1beta1.ManagedAgent {
		ma := agent(typ, "m")
		ma.Spec.Model.Backend = platformv1beta1.ModelBackendVendor
		ma.Spec.Model.Vendor = &platformv1beta1.ModelVendorSpec{Name: "anthropic"}
		return ma
	}
	unsandboxed := agent("gated", "m")
	unsandboxed.Spec.Sandbox.Enabled = nil
	for _, tc := range []struct {
		name string
		ma   *platformv1beta1.ManagedAgent
		gp   *platformv1beta1.GuardrailPolicy
		want string
	}{
		{"another provider", agent("gemini", "m"), policy("intutic", ""), ""},
		{"a Chat Completions class on any model", agent("chat", "claude-sonnet-5-5"), policy("intutic-proxy", "sops"), ""},
		{"the SOPs ConfigMap is missing", agent("chat", "m"), policy("intutic-proxy", "nope"), "SOPsNotFound"},
		{"the Gemini API, which the guardian translates for the proxy", agent("gemini", "gemini-3"), policy("intutic-proxy", ""), ""},
		// The guardian names each call's model for its wire, so the proxy serves both on any model.
		{"Messages on a Claude model", agent("messages", "claude-sonnet-5-5"), policy("intutic-proxy", ""), ""},
		{"Messages on another model", agent("messages", "qwen3"), policy("intutic-proxy", ""), ""},
		{"Responses on another model", agent("responses", "gpt-5"), policy("intutic-proxy", ""), ""},
		{"Responses on a Claude model", agent("responses", "claude-sonnet-5-5"), policy("intutic-proxy", ""), ""},
		{"a class not there yet", agent("missing", "m"), policy("intutic-proxy", ""), ""},
		{"a vendor-hosted model", vendor("chat"), policy("intutic-proxy", ""), "VendorModelUnsupported"},
		// The gates govern what the proxy cannot see, with the SOP keys they enforce.
		{"the Gemini API, gated", agent("gated", "gemini-3"), withGates(policy("intutic-proxy", "deny")), ""},
		{"a vendor-hosted model, gated", vendor("gated"), withGates(policy("intutic-proxy", "sops")), ""},
		{"gated, with keys only the proxy enforces", vendor("gated"), withGates(policy("intutic-proxy", "deny")), "SOPKeysNeedTheProxy"},
		{"gated, with deny_tools and hook_rule, which the gates enforce", vendor("gated"), withGates(policy("intutic-proxy", "gate-keys")), ""},
		{"gated where the proxy sees the calls too", agent("gated-chat", "m"), withGates(policy("intutic-proxy", "deny")), ""},
		{"gates for a class that does not ask them", agent("chat", "m"), withGates(policy("intutic-proxy", "")), "ToolGatesUnsupported"},
		{"gates for an agent with no sandbox", unsandboxed, withGates(policy("intutic-proxy", "")), "ToolGatesNeedSandbox"},
	} {
		reason, msg, err := intuticProxyProblem(context.Background(), c, tc.ma, tc.gp)
		if err != nil || reason != tc.want {
			t.Errorf("%s: %q (%s), %v; want %q", tc.name, reason, msg, err, tc.want)
		}
	}

	// The proxy is rendered, and the guardian names models for it, exactly where it governs.
	guardrails.Register(intuticshim.IntuticProxyProviderName, func() guardrails.Provider { return &intuticshim.IntuticProxy{} })
	for _, tc := range []struct {
		ma   *platformv1beta1.ManagedAgent
		gp   *platformv1beta1.GuardrailPolicy
		want bool
	}{
		{agent("messages", "qwen3"), policy("intutic-proxy", ""), true},
		{agent("gemini", "gemini-3"), policy("intutic-proxy", ""), true}, // the guardian translates the Gemini API
		{vendor("chat"), policy("intutic-proxy", ""), false},
		{agent("chat", "m"), policy("intutic", ""), false},
	} {
		if ip := intuticProxyFor(tc.ma, tc.gp); (ip != nil) != tc.want {
			t.Errorf("%s under %s: proxy %v, want %v", tc.ma.Spec.Harness.Type, tc.gp.Spec.Provider, ip != nil, tc.want)
		}
	}
}

// The kagent-routed shape: the Intutic proxy joins the guardian's Deployment pod, the guardian's
// readiness answering for it, with its volumes.
func TestTheGuardianDeploymentCarriesTheIntuticProxy(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"}}
	ip := &intuticshim.IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev"}
	opts := &sandbox.GuardianOptions{Container: (&intuticshim.Intutic{}).RenderSidecar(platformv1beta1.GuardrailPolicy{}),
		UpstreamBaseURL: "http://litellm:4000", ConfigMapName: "a-guardian", UpstreamAPIKeySecretName: "key",
		Intutic: &sandbox.IntuticOptions{Container: ip.RenderProxyContainer(intuticshim.IntuticRelayURL)}}
	d := buildGuardianDeployment(ma, opts, "ghcr.io/intutic/guardian:dev", true, false)
	pod := d.Spec.Template.Spec
	// The proxy listens on the pod's localhost, where the kubelet's probes do not reach: the
	// guardian's /healthz answers for it (Proxy.IntuticReady).
	if len(pod.Containers) != 2 || pod.Containers[1].Name != intuticshim.IntuticProxyContainerName ||
		pod.Containers[1].ReadinessProbe != nil || pod.Containers[0].ReadinessProbe.HTTPGet.Path != "/healthz" {
		t.Fatalf("containers = %+v, want the guardian, probed, and the Intutic proxy, not", pod.Containers)
	}
	env := map[string]string{}
	for _, e := range pod.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["GUARDIAN_UPSTREAM_BASE_URL"] != intuticshim.IntuticProxyURL || env["GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL"] != "http://litellm:4000" {
		t.Errorf("the guardian forwards to %q and relays to %q, want the Intutic proxy and the router", env["GUARDIAN_UPSTREAM_BASE_URL"], env["GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL"])
	}
	names := map[string]bool{}
	for _, v := range pod.Volumes {
		names[v.Name] = true
	}
	if !names[intuticshim.IntuticSOPsVolumeName] || !names[intuticshim.IntuticHomeVolumeName] {
		t.Errorf("volumes = %v, want the Intutic proxy's", names)
	}
}

// An external agent's own model's calls run off the platform: no Intutic proxy can front them,
// unless it calls the platform's models (spec.model) through its own endpoint.
func TestAnExternalAgentUnderTheIntuticProxyCallsItsOwnModelEndpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gp := &platformv1beta1.GuardrailPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "p"},
		Spec: platformv1beta1.GuardrailPolicySpec{Provider: intuticshim.IntuticProxyProviderName}}
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "ext"},
		Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: "External",
			External: &platformv1beta1.ExternalHarness{URL: "https://agent.example.com/"}},
			Guardrails: platformv1beta1.GuardrailSpec{PolicyRef: "p"}}}
	guardrails.Register(intuticshim.IntuticProxyProviderName, func() guardrails.Provider { return &intuticshim.IntuticProxy{} })
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gp).Build()
	r := &GuardrailReconciler{Client: c}
	o, err := r.reconcileExternal(context.Background(), ma)
	if err != nil || o.Reason != "ExternalAgentUnsupported" || o.Status != metav1.ConditionFalse {
		t.Errorf("an agent bringing its own model: outcome = %+v, %v; want ExternalAgentUnsupported", o, err)
	}
	// With a spec.model it calls the platform's models, through its own endpoint: a guardian with
	// the Intutic proxy, on the gateway.
	ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}
	if o, err := r.reconcileExternal(context.Background(), ma); err != nil || o.Reason != "ModelRouterNotConfigured" {
		t.Errorf("no router or gateway: outcome = %+v, %v; want ModelRouterNotConfigured", o, err)
	}
	if got, err := externalModelEndpoint(context.Background(), c, ma, "agentidp-gateway", "agentidp-system"); err != nil ||
		got != "http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/agents/team/ext/v1" {
		t.Errorf("endpoint = %q, %v; want the agent's own", got, err)
	}
	gp.Spec.Provider = "intutic"
	if err := c.Update(context.Background(), gp); err != nil {
		t.Fatal(err)
	}
	if got, _ := externalModelEndpoint(context.Background(), c, ma, "agentidp-gateway", "agentidp-system"); got != "http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/v1" {
		t.Errorf("under provider intutic, endpoint = %q; want the gateway's model router route", got)
	}
}

// With intutic.toolGates the sandbox gets the gates, whose control plane is the guardian beside
// them or, for a vendor-hosted agent, its egress gateway; and the proxy leaves review_before: and
// closed_lanes: to them.
func TestToolGatesAreRenderedWithTheirControlPlane(t *testing.T) {
	guardrails.Register(intuticshim.IntuticProxyProviderName, func() guardrails.Provider {
		return &intuticshim.IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev", GatesImage: "ghcr.io/intutic/intutic-gates:dev"}
	})
	gp := &platformv1beta1.GuardrailPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "p"},
		Spec: platformv1beta1.GuardrailPolicySpec{Provider: intuticshim.IntuticProxyProviderName,
			Intutic: &platformv1beta1.GuardrailIntuticSpec{SOPsConfigMapRef: "sops", ToolGates: true}}}
	envOf := func(c corev1.Container) map[string]string {
		out := map[string]string{}
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"}}
	opts := guardianRenderer{}.options(ma, gp, intuticProxyProvider(gp), "", "cm", "key")
	if opts.Gates == nil || envOf(opts.Gates.Container)["INTUTIC_CONTROL_PLANE_URL"] != "http://127.0.0.1:4000" || opts.Gates.SOPsConfigMap != "sops" {
		t.Fatalf("gates = %+v, want them asking the guardian beside them", opts.Gates)
	}
	if envOf(opts.Intutic.Container)["INTUTIC_HOLDS_AT_GATES"] != "1" {
		t.Errorf("the proxy must leave the holds to the gates: %v", opts.Intutic.Container.Env)
	}
	ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendVendor, Vendor: &platformv1beta1.ModelVendorSpec{Name: "anthropic"}}
	opts = guardianRenderer{}.options(ma, gp, nil, "", "cm", "")
	if opts.Gates == nil || envOf(opts.Gates.Container)["INTUTIC_CONTROL_PLANE_URL"] != GuardianEgressURL(ma) || opts.Intutic != nil {
		t.Errorf("vendor: gates = %+v, proxy = %+v; want the gates asking the egress gateway, and no proxy", opts.Gates, opts.Intutic)
	}
	// A coding CLI's own hook gate, when its class names one.
	opts = guardianRenderer{}.options(ma, gp, nil, "cursor", "cm", "")
	if !opts.Gates.Hooks || envOf(opts.Gates.Container)["INTUTIC_GATES_HOOKS"] != "cursor" {
		t.Errorf("hooks: gates = %+v, want Cursor's hook gate installed", opts.Gates)
	}
}
