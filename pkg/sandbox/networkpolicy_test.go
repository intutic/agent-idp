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

package sandbox

import (
	"slices"
	"testing"

	"github.com/intutic/agent-idp/pkg/harness"
)

func TestBuildNetworkPolicyNarrowsSystemIngressToTheNamedCallers(t *testing.T) {
	np := BuildNetworkPolicy("team-a", "kagent", "agentidp-system", []map[string]string{
		{"gateway.networking.k8s.io/gateway-name": "agentidp-gateway"},
		{"app": "agentidp-gateway-extproc"},
	}, nil)
	ingress := np["ingress"].([]any)
	if len(ingress) != 2 {
		t.Fatalf("ingress rules = %d, want same-namespace + system callers", len(ingress))
	}
	from := ingress[1].(map[string]any)["from"].([]any)
	if len(from) != 2 {
		t.Fatalf("system ingress peers = %d, want one per caller", len(from))
	}
	for i, want := range []string{"agentidp-gateway", "agentidp-gateway-extproc"} {
		peer := from[i].(map[string]any)
		ns := peer["namespaceSelector"].(map[string]any)["matchLabels"].(map[string]any)["kubernetes.io/metadata.name"]
		if ns != "agentidp-system" {
			t.Errorf("peer %d namespace = %v, want agentidp-system (labels must be matched in the system namespace only)", i, ns)
		}
		labels := peer["podSelector"].(map[string]any)["matchLabels"].(map[string]any)
		found := false
		for _, v := range labels {
			found = found || v == want
		}
		if !found {
			t.Errorf("peer %d podSelector = %v, want %s", i, labels, want)
		}
	}
	// The agent namespace keeps admitting every pod (the in-namespace probe pattern).
	same := ingress[0].(map[string]any)["from"].([]any)[0].(map[string]any)
	if sel := same["podSelector"].(map[string]any); len(sel) != 0 {
		t.Errorf("same-namespace podSelector = %v, want empty", sel)
	}
}

func TestBuildNetworkPolicyWithoutCallersAdmitsTheSystemNamespace(t *testing.T) {
	np := BuildNetworkPolicy("team-a", "kagent", "agentidp-system", nil, nil)
	from := np["ingress"].([]any)[1].(map[string]any)["from"].([]any)
	if len(from) != 1 {
		t.Fatalf("peers = %d, want the whole-namespace fallback", len(from))
	}
	if sel := from[0].(map[string]any)["podSelector"].(map[string]any); len(sel) != 0 {
		t.Errorf("fallback podSelector = %v, want empty (no gateway means no narrower identity exists)", sel)
	}
}

func TestBuildNetworkPolicyAdmitsInClusterTools(t *testing.T) {
	tools := []harness.ResolvedTool{
		{Name: "search", URL: "http://search:9090/mcp"},                  // the agent's own namespace
		{Name: "notes", URL: "http://notes.tools.svc.cluster.local/mcp"}, // another namespace, default port
		{Name: "notes-again", URL: "http://notes.tools.svc/other"},       // same namespace and port: one rule
		{Name: "secure", URL: "https://vault.secrets.svc:8443/mcp"},      // https with a port
		{Name: "public", URL: "https://api.example.com/mcp"},             // outside: through the egress proxy
		{Name: "by-ip", URL: "http://10.0.0.5:8080/mcp"},                 // no Service name to scope to
		{Name: "ambiguous", URL: "http://search.team-b:9090/mcp"},        // could be a public host
		{Name: "memory", URL: "http://memory-mcp.agentidp-system.svc.cluster.local/mcp/team-a/n"},
	}
	egress := BuildNetworkPolicy("team-a", "kagent", "agentidp-system", nil, tools)["egress"].([]any)
	type pinhole struct {
		ns   string
		port int64
	}
	got := make([]pinhole, 0, len(egress)-4)
	for _, r := range egress[4:] { // after DNS, kagent, the system namespace and the guardian
		rule := r.(map[string]any)
		peer := rule["to"].([]any)[0].(map[string]any)
		ns := peer[jsonKeyNamespaceSelector].(map[string]any)[jsonKeyMatchLabels].(map[string]any)[namespaceMetadataNameLabel].(string)
		got = append(got, pinhole{ns, rule["ports"].([]any)[0].(map[string]any)["port"].(int64)})
	}
	want := []pinhole{{"team-a", 9090}, {"tools", 80}, {"secrets", 8443}, {"agentidp-system", 80}}
	if !slices.Equal(got, want) {
		t.Errorf("tool pinholes = %v, want %v", got, want)
	}
}
