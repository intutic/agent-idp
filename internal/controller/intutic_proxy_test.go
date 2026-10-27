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
	sops := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "sops"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sops,
		class("chat", ""), class("messages", "anthropic"), class("responses", "responses"), class("gemini", "gemini")).Build()
	policy := func(provider, sopsRef string) *platformv1beta1.GuardrailPolicy {
		gp := &platformv1beta1.GuardrailPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "p"},
			Spec: platformv1beta1.GuardrailPolicySpec{Provider: provider}}
		if sopsRef != "" {
			gp.Spec.Intutic = &platformv1beta1.GuardrailIntuticSpec{SOPsConfigMapRef: sopsRef}
		}
		return gp
	}
	agent := func(typ, model string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: typ},
				Model: platformv1beta1.ModelSpec{Model: model}}}
	}
	for _, tc := range []struct {
		name string
		ma   *platformv1beta1.ManagedAgent
		gp   *platformv1beta1.GuardrailPolicy
		want string
	}{
		{"another provider", agent("gemini", "m"), policy("intutic", ""), ""},
		{"a Chat Completions class on any model", agent("chat", "claude-sonnet-5-5"), policy("intutic-proxy", "sops"), ""},
		{"the SOPs ConfigMap is missing", agent("chat", "m"), policy("intutic-proxy", "nope"), "SOPsNotFound"},
		{"the Gemini API", agent("gemini", "gemini-3"), policy("intutic-proxy", ""), "ModelAPIUnsupported"},
		{"Messages on a Claude model", agent("messages", "claude-sonnet-5-5"), policy("intutic-proxy", ""), ""},
		{"Messages on another model", agent("messages", "qwen3"), policy("intutic-proxy", ""), "ModelAPIUnsupported"},
		{"Responses on another model", agent("responses", "gpt-5"), policy("intutic-proxy", ""), ""},
		{"Responses on a Claude model", agent("responses", "claude-sonnet-5-5"), policy("intutic-proxy", ""), "ModelAPIUnsupported"},
		{"a class not there yet", agent("missing", "m"), policy("intutic-proxy", ""), ""},
		{"a vendor-hosted model", func() *platformv1beta1.ManagedAgent {
			ma := agent("chat", "m")
			ma.Spec.Model.Backend = platformv1beta1.ModelBackendVendor
			ma.Spec.Model.Vendor = &platformv1beta1.ModelVendorSpec{Name: "anthropic"}
			return ma
		}(), policy("intutic-proxy", ""), "VendorModelUnsupported"},
	} {
		reason, msg, err := intuticProxyProblem(context.Background(), c, tc.ma, tc.gp)
		if err != nil || reason != tc.want {
			t.Errorf("%s: %q (%s), %v; want %q", tc.name, reason, msg, err, tc.want)
		}
	}
}

// The kagent-routed shape: the Intutic proxy joins the guardian's Deployment pod, ready on its
// own health endpoint, with its volumes.
func TestTheGuardianDeploymentCarriesTheIntuticProxy(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"}}
	ip := &intuticshim.IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev"}
	opts := &sandbox.GuardianOptions{Container: (&intuticshim.Intutic{}).RenderSidecar(platformv1beta1.GuardrailPolicy{}),
		UpstreamBaseURL: "http://litellm:4000", ConfigMapName: "a-guardian", UpstreamAPIKeySecretName: "key",
		Intutic: &sandbox.IntuticOptions{Container: ip.RenderProxyContainer("http://litellm:4000")}}
	d := buildGuardianDeployment(ma, opts, "ghcr.io/intutic/guardian:dev", true, false)
	pod := d.Spec.Template.Spec
	if len(pod.Containers) != 2 || pod.Containers[1].Name != intuticshim.IntuticProxyContainerName ||
		pod.Containers[1].ReadinessProbe == nil || pod.Containers[1].ReadinessProbe.HTTPGet.Path != "/health" {
		t.Fatalf("containers = %+v, want the guardian and the Intutic proxy with its readiness probe", pod.Containers)
	}
	for _, e := range pod.Containers[0].Env {
		if e.Name == "GUARDIAN_UPSTREAM_BASE_URL" && e.Value != intuticshim.IntuticProxyURL {
			t.Errorf("the guardian forwards to %s, want the Intutic proxy", e.Value)
		}
	}
	names := map[string]bool{}
	for _, v := range pod.Volumes {
		names[v.Name] = true
	}
	if !names[intuticshim.IntuticSOPsVolumeName] || !names[intuticshim.IntuticHomeVolumeName] {
		t.Errorf("volumes = %v, want the Intutic proxy's", names)
	}
}

// An external agent's model calls run off the platform: no Intutic proxy can front them.
func TestAnExternalAgentUnderTheIntuticProxyIsNotReady(t *testing.T) {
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
	r := &GuardrailReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(gp).Build()}
	o, err := r.reconcileExternal(context.Background(), ma)
	if err != nil || o.Reason != "ExternalAgentUnsupported" || o.Status != metav1.ConditionFalse {
		t.Errorf("outcome = %+v, %v; want ExternalAgentUnsupported", o, err)
	}
}
