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
	"testing"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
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
	ma := &platformv1alpha1.ManagedAgent{
		Spec: platformv1alpha1.ManagedAgentSpec{
			Model: platformv1alpha1.ModelSpec{Model: "test-model"},
		},
	}
	tools := []ResolvedTool{
		{Name: "customer-search", URL: "http://customer-search.default.svc:8080", CredentialSecretName: "tb-customer-search-cred"},
		{Name: "no-credential-tool", URL: "http://public-tool.default.svc:9090"},
	}

	env := BuildEnv(ma, "http://model.internal/v1", tools, "")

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
	ma := &platformv1alpha1.ManagedAgent{}

	find := func(env []any, name string) map[string]any {
		for _, e := range env {
			m := e.(map[string]any)
			if m["name"] == name {
				return m
			}
		}
		return nil
	}

	withURL := BuildEnv(ma, "", nil, "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/my-agent/")
	entry := find(withURL, A2AURLEnvVar)
	if entry == nil {
		t.Fatal("missing AGENTIDP_A2A_URL entry when a2aURL is set")
	}
	if entry["value"] != "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/my-agent/" {
		t.Errorf("AGENTIDP_A2A_URL value = %v", entry["value"])
	}

	withoutURL := BuildEnv(ma, "", nil, "")
	if find(withoutURL, A2AURLEnvVar) != nil {
		t.Error("AGENTIDP_A2A_URL should be omitted when a2aURL is empty (no gateway configured)")
	}
}
