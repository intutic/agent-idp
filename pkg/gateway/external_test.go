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

func TestParseExternalURL(t *testing.T) {
	cases := []struct {
		in, host, path string
		port           int32
		wantErr        bool
	}{
		{in: "https://remote.example.com", host: "remote.example.com", port: 443, path: "/"},
		{in: "https://Remote.Example.com:8443/agents/helper", host: "remote.example.com", port: 8443, path: "/agents/helper/"},
		{in: "https://10.0.0.5/a2a/", host: "10.0.0.5", port: 443, path: "/a2a/"},
		{in: "http://remote.example.com/", wantErr: true},
		{in: "https:///nohost", wantErr: true},
		{in: "https://remote.example.com:0/", wantErr: true},
	}
	for _, c := range cases {
		host, port, path, err := ParseExternalURL(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseExternalURL(%q) error = %v, want error %v", c.in, err, c.wantErr)
			continue
		}
		if !c.wantErr && (host != c.host || port != c.port || path != c.path) {
			t.Errorf("ParseExternalURL(%q) = %q %d %q, want %q %d %q", c.in, host, port, path, c.host, c.port, c.path)
		}
	}
}

func TestBuildExternalBackend(t *testing.T) {
	u, err := BuildExternalBackend("team", "remote", ExternalTarget{
		Host: "Remote.Example.com", Port: 8443, Path: "/a2a/", CASecret: "remote-ca", ClientCertSecret: "remote-client",
		BearerSecret: "remote-token", BearerKey: "token",
	})
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != AgentgatewayBackendGVK || u.GetName() != "remote-a2a" || u.GetNamespace() != "team" {
		t.Errorf("identity = %s %s/%s", u.GroupVersionKind(), u.GetNamespace(), u.GetName())
	}
	a2a, _, _ := unstructured.NestedMap(u.Object, "spec", "a2a")
	if !reflect.DeepEqual(a2a, map[string]any{"host": "Remote.Example.com", "port": int64(8443)}) {
		t.Errorf("a2a = %v", a2a)
	}
	tls, _, _ := unstructured.NestedMap(u.Object, "spec", "policies", "tls")
	want := map[string]any{
		"sni":                "remote.example.com",
		"caCertificateRefs":  []any{map[string]any{"kind": "Secret", "name": "remote-ca"}},
		"mtlsCertificateRef": []any{map[string]any{"name": "remote-client"}},
	}
	if !reflect.DeepEqual(tls, want) {
		t.Errorf("tls = %v, want %v", tls, want)
	}
	auth, _, _ := unstructured.NestedMap(u.Object, "spec", "policies", "auth")
	if !reflect.DeepEqual(auth, map[string]any{"secretRef": map[string]any{"name": "remote-token", "key": "token"}}) {
		t.Errorf("auth = %v", auth)
	}

	// No credential and an IP host: TLS with the system roots, no SNI, no auth policy.
	u, err = BuildExternalBackend("team", "remote", ExternalTarget{Host: "10.0.0.5", Port: 443})
	if err != nil {
		t.Fatal(err)
	}
	policies, _, _ := unstructured.NestedMap(u.Object, "spec", "policies")
	if !reflect.DeepEqual(policies, map[string]any{"tls": map[string]any{}}) {
		t.Errorf("policies = %v: an External backend always speaks TLS and sends nothing it was not given", policies)
	}

	if _, err := BuildExternalBackend("team", "remote", ExternalTarget{Host: "h", Port: 443, BearerSecret: "s"}); err == nil {
		t.Error("a bearer Secret without its key must be an error")
	}
}

func TestRewriteHostname(t *testing.T) {
	route, err := BuildA2ARoute("gw", "agentidp-system", "team", "remote", "/a2a/", 8443)
	if err != nil {
		t.Fatal(err)
	}
	card, err := BuildA2ACardRoute("gw", "agentidp-system", "team", "remote", "/a2a/", 8443)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*unstructured.Unstructured{route, card} {
		if err := RewriteHostname(r, "remote.example.com"); err != nil {
			t.Fatal(err)
		}
		rules, _, _ := unstructured.NestedSlice(r.Object, "spec", "rules")
		for _, rule := range rules {
			filter := rule.(map[string]any)["filters"].([]any)[0].(map[string]any)
			if got := filter["urlRewrite"].(map[string]any)["hostname"]; got != "remote.example.com" {
				t.Errorf("%s: hostname = %v", r.GetName(), got)
			}
		}
	}
}

func TestModelRouteForwardsTheAgentsModelPathToItsGuardian(t *testing.T) {
	u, err := BuildModelRoute("agentidp-gateway", "agentidp-system", "team", "ext", "ext-guardian", 4000)
	if err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	match := rule["matches"].([]any)[0].(map[string]any)["path"].(map[string]any)
	rewrite := rule["filters"].([]any)[0].(map[string]any)["urlRewrite"].(map[string]any)["path"].(map[string]any)
	ref := rule["backendRefs"].([]any)[0].(map[string]any)
	if match["value"] != "/llm/agents/team/ext/" || rewrite["replacePrefixMatch"] != "/" || ref["name"] != "ext-guardian" ||
		ref["port"] != int64(4000) || ref["kind"] != nil || u.GetName() != "ext-llm" {
		t.Errorf("route = %v", u.Object)
	}
	want := "http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/agents/team/ext/v1"
	if got := ModelEndpoint("agentidp-gateway", "agentidp-system", "team", "ext"); got != want {
		t.Errorf("endpoint = %s", got)
	}
}
