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

package harness

import (
	"strings"
	"testing"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestEnvVarName(t *testing.T) {
	cases := []struct {
		toolName string
		suffix   string
		want     string
	}{
		{"customer-search", "URL", "TOOL_CUSTOMER_SEARCH_URL"},
		{"weather", "TOKEN", "TOOL_WEATHER_TOKEN"},
		{"already_snake", "URL", "TOOL_ALREADY_SNAKE_URL"},
		{"Mixed.Case--Name", "URL", "TOOL_MIXED_CASE_NAME_URL"},
		{"trailing-dash-", "URL", "TOOL_TRAILING_DASH_URL"},
	}
	for _, tc := range cases {
		if got := envVarName(tc.toolName, tc.suffix); got != tc.want {
			t.Errorf("envVarName(%q, %q) = %q, want %q", tc.toolName, tc.suffix, got, tc.want)
		}
	}
}

func TestBuildEnv_Tools(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{
		Spec: platformv1beta1.ManagedAgentSpec{
			Model: platformv1beta1.ModelSpec{Model: "test-model"},
		},
	}
	tools := []ResolvedTool{
		{Name: "customer-search", URL: "http://customer-search.default.svc:8080", CredentialSecretName: "tb-customer-search-cred"},
		{Name: "no-credential-tool", URL: "http://public-tool.default.svc:9090"},
	}

	env := BuildEnv(ma, "http://model.internal/v1", ma.Spec.Model.Model, tools, "")

	find := func(name string) map[string]any {
		for _, e := range env {
			m := e.(map[string]any)
			if m["name"] == name {
				return m
			}
		}
		return nil
	}

	urlEntry := find("TOOL_CUSTOMER_SEARCH_URL")
	if urlEntry == nil {
		t.Fatal("missing TOOL_CUSTOMER_SEARCH_URL entry")
	}
	if urlEntry["value"] != "http://customer-search.default.svc:8080" {
		t.Errorf("TOOL_CUSTOMER_SEARCH_URL value = %v, want the resolved URL", urlEntry["value"])
	}

	tokenEntry := find("TOOL_CUSTOMER_SEARCH_TOKEN")
	if tokenEntry == nil {
		t.Fatal("missing TOOL_CUSTOMER_SEARCH_TOKEN entry")
	}
	valueFrom, ok := tokenEntry["valueFrom"].(map[string]any)
	if !ok {
		t.Fatalf("TOOL_CUSTOMER_SEARCH_TOKEN has no valueFrom (credential must never be a plain value): %#v", tokenEntry)
	}
	secretKeyRef, ok := valueFrom["secretKeyRef"].(map[string]any)
	if !ok {
		t.Fatalf("valueFrom has no secretKeyRef: %#v", valueFrom)
	}
	if secretKeyRef["name"] != "tb-customer-search-cred" || secretKeyRef["key"] != credentialSecretKey {
		t.Errorf("secretKeyRef = %#v, want name=tb-customer-search-cred key=%s", secretKeyRef, credentialSecretKey)
	}

	if find("TOOL_NO_CREDENTIAL_TOOL_URL") == nil {
		t.Error("missing TOOL_NO_CREDENTIAL_TOOL_URL entry")
	}
	if find("TOOL_NO_CREDENTIAL_TOOL_TOKEN") != nil {
		t.Error("TOOL_NO_CREDENTIAL_TOOL_TOKEN should be omitted when CredentialSecretName is empty")
	}
}

func TestBuildEnv_A2AURL(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{}

	find := func(env []any, name string) map[string]any {
		for _, e := range env {
			m := e.(map[string]any)
			if m["name"] == name {
				return m
			}
		}
		return nil
	}

	withURL := BuildEnv(ma, "", ma.Spec.Model.Model, nil, "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/my-agent/")
	entry := find(withURL, A2AURLEnvVar)
	if entry == nil {
		t.Fatal("missing AGENTIDP_A2A_URL entry when a2aURL is set")
	}
	if entry["value"] != "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/my-agent/" {
		t.Errorf("AGENTIDP_A2A_URL value = %v", entry["value"])
	}

	withoutURL := BuildEnv(ma, "", ma.Spec.Model.Model, nil, "")
	if find(withoutURL, A2AURLEnvVar) != nil {
		t.Error("AGENTIDP_A2A_URL should be omitted when a2aURL is empty (no gateway configured)")
	}
}

func TestBuildEnv_TurnTimeout(t *testing.T) {
	value := func(env []any) any {
		for _, e := range env {
			if m := e.(map[string]any); m["name"] == TurnTimeoutEnvVar {
				return m["value"]
			}
		}
		return nil
	}
	ma := &platformv1beta1.ManagedAgent{}
	if v := value(BuildEnv(ma, "", "", nil, "")); v != nil {
		t.Errorf("no turnTimeoutSeconds: %s = %v, want it absent", TurnTimeoutEnvVar, v)
	}
	seconds := int32(1800)
	ma.Spec.Harness.TurnTimeoutSeconds = &seconds
	if v := value(BuildEnv(ma, "", "", nil, "")); v != "1800" {
		t.Errorf("turnTimeoutSeconds 1800: %s = %v", TurnTimeoutEnvVar, v)
	}
}

func TestProxyEnv(t *testing.T) {
	if got := ProxyEnv(""); got != nil {
		t.Errorf("no proxy → no env, got %v", got)
	}
	env := ProxyEnv("http://planner-guardian.team-a.svc.cluster.local:4001")
	if len(env) != 3 {
		t.Fatalf("want HTTP_PROXY, HTTPS_PROXY, NO_PROXY, got %v", env)
	}
	byName := map[string]string{}
	for _, e := range env {
		m := e.(map[string]any)
		byName[m["name"].(string)] = m["value"].(string)
	}
	if byName["HTTPS_PROXY"] != "http://planner-guardian.team-a.svc.cluster.local:4001" || byName["HTTP_PROXY"] != byName["HTTPS_PROXY"] {
		t.Errorf("proxy vars: %v", byName)
	}
	if byName["NO_PROXY"] == "" || !containsAll(byName["NO_PROXY"], "localhost", ".svc", ".cluster.local") {
		t.Errorf("NO_PROXY must keep in-cluster calls direct: %q", byName["NO_PROXY"])
	}
}

func TestProxyEnvKeepsAToolNamedByItsServiceAloneDirect(t *testing.T) {
	// A tool URL may name its Service alone (a Service in the agent's namespace, which the
	// sandbox's NetworkPolicy admits): no NO_PROXY suffix covers a name without dots, so it is
	// listed. A dotted in-cluster name is covered already; a tool off the cluster is not listed.
	env := ProxyEnv("http://g:4001", ResolvedTool{Name: "a", URL: "http://tools-mcp:8080/mcp"},
		ResolvedTool{Name: "b", URL: "http://search.tools.svc.cluster.local/mcp"}, ResolvedTool{Name: "c", URL: "https://api.example.com/mcp"},
		ResolvedTool{Name: "d", URL: "http://tools-mcp:9090/other"}, ResolvedTool{Name: "e"})
	noProxy := env[2].(map[string]any)["value"].(string)
	if want := "localhost,127.0.0.1,.svc,.svc.cluster.local,.cluster.local,tools-mcp"; noProxy != want {
		t.Errorf("NO_PROXY = %q, want %q", noProxy, want)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func TestBuildEnv_ProtocolOnlyWhenSet(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{Spec: platformv1beta1.ManagedAgentSpec{Model: platformv1beta1.ModelSpec{Model: "m"}}}
	env := BuildEnv(ma, "", "m", []ResolvedTool{
		{Name: "echo-provider", URL: "http://mock-utcp:8080/utcp", CredentialSecretName: "tb-echo-cred", Protocol: "utcp"},
		{Name: "mcp-tool", URL: "http://mock-mcp:8080/mcp"},
	}, "")
	names := map[string]string{}
	for _, e := range env {
		m := e.(map[string]any)
		if v, ok := m["value"].(string); ok {
			names[m["name"].(string)] = v
		} else {
			names[m["name"].(string)] = "<secret>"
		}
	}
	if names["TOOL_ECHO_PROVIDER_PROTOCOL"] != "utcp" || names["TOOL_ECHO_PROVIDER_URL"] != "http://mock-utcp:8080/utcp" ||
		names["TOOL_ECHO_PROVIDER_TOKEN"] != "<secret>" {
		t.Errorf("utcp tool env = %v", names)
	}
	if _, ok := names["TOOL_MCP_TOOL_PROTOCOL"]; ok {
		t.Error("a tool without a protocol must not get a PROTOCOL variable (goldens untouched)")
	}
}
