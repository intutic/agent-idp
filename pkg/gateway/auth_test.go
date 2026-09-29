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

package gateway

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestBuildA2AAuthPolicy(t *testing.T) {
	providers := []JWTProvider{
		{Issuer: "https://kubernetes.default.svc.cluster.local", Audiences: []string{"agentidp-gateway"},
			JWKSURL: "http://agentidp-gateway-extproc.agentidp-system.svc.cluster.local:8080/jwks/kubernetes"},
		{Issuer: "https://api.example.com/dex", Audiences: []string{"agentidp-gateway"}, JWKSURL: "http://dex.agentidp-system.svc.cluster.local:5556/dex/keys"},
	}
	u, err := BuildA2AAuthPolicy("team", "helper", providers)
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != AgentgatewayPolicyGVK || u.GetName() != "helper-a2a-auth" || u.GetNamespace() != "team" {
		t.Errorf("identity = %s %s/%s", u.GroupVersionKind(), u.GetNamespace(), u.GetName())
	}
	targets, _, _ := unstructured.NestedSlice(u.Object, "spec", "targetRefs")
	if want := []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": "helper-a2a"}}; !reflect.DeepEqual(targets, want) {
		t.Errorf("targetRefs = %v: the policy guards the agent's A2A route only, never the Gateway's tool routes", targets)
	}
	jwt, _, _ := unstructured.NestedMap(u.Object, "spec", "traffic", "jwtAuthentication")
	if jwt["mode"] != "Strict" {
		t.Errorf("mode = %v: a missing token must be refused", jwt["mode"])
	}
	if _, ok := jwt["preserveToken"]; ok {
		t.Error("preserveToken must stay unset: the gateway removes the caller's token before the upstream")
	}
	ps := jwt["providers"].([]any)
	second := ps[1].(map[string]any)
	if len(ps) != 2 || second["issuer"] != "https://api.example.com/dex" ||
		!reflect.DeepEqual(second["jwks"], map[string]any{"remote": map[string]any{"url": providers[1].JWKSURL, "cacheDuration": "5m"}}) {
		t.Errorf("providers = %v", ps)
	}

	if _, err := BuildA2AAuthPolicy("team", "helper", nil); err == nil {
		t.Error("no providers must be an error, never an open route")
	}
	if _, err := BuildA2AAuthPolicy("team", "helper", []JWTProvider{{Issuer: "x"}}); err == nil {
		t.Error("a provider without keys or audiences must be an error")
	}
}

func TestBuildA2ACardRoute(t *testing.T) {
	for rewrite, want := range map[string]string{"/": "/.well-known/agent-card.json", "/agents/team/helper": "/agents/team/helper/.well-known/agent-card.json"} {
		u, err := BuildA2ACardRoute("agentidp-gateway", "agentidp-system", "team", "helper", rewrite, 8080)
		if err != nil {
			t.Fatal(err)
		}
		if u.GetName() != "helper-a2a-card" {
			t.Errorf("name = %q", u.GetName())
		}
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
		if len(rules) != len(CardPaths) {
			t.Fatalf("rules = %d, want one per card path", len(rules))
		}
		first := rules[0].(map[string]any)
		match := first["matches"].([]any)[0].(map[string]any)
		if match["method"] != "GET" || !reflect.DeepEqual(match["path"], map[string]any{"type": "Exact", "value": "/a2a/team/helper/.well-known/agent-card.json"}) {
			t.Errorf("match = %v: only a GET of the card path is anonymous", match)
		}
		got, _, _ := unstructured.NestedString(first["filters"].([]any)[0].(map[string]any), "urlRewrite", "path", "replaceFullPath")
		if got != want {
			t.Errorf("rewrite %q: replaceFullPath = %q, want %q", rewrite, got, want)
		}
	}
}
