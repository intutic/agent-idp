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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestAgentPath(t *testing.T) {
	if got := AgentPath("default", "my-agent"); got != "/a2a/default/my-agent" {
		t.Errorf("AgentPath = %q, want /a2a/default/my-agent", got)
	}
}

func TestBuildA2ABackend(t *testing.T) {
	u, err := BuildA2ABackend("default", "my-agent", "my-agent.default.svc.cluster.local", 8080)
	if err != nil {
		t.Fatalf("BuildA2ABackend: %v", err)
	}
	if got := u.GroupVersionKind(); got != AgentgatewayBackendGVK {
		t.Errorf("GVK = %v, want %v", got, AgentgatewayBackendGVK)
	}
	if got := u.GetName(); got != "my-agent-a2a" {
		t.Errorf("name = %q, want my-agent-a2a", got)
	}
	host, found, err := unstructured.NestedString(u.Object, "spec", "a2a", "host")
	if err != nil || !found || host != "my-agent.default.svc.cluster.local" {
		t.Errorf("spec.a2a.host = %q found=%v err=%v", host, found, err)
	}
	port, found, err := unstructured.NestedInt64(u.Object, "spec", "a2a", "port")
	if err != nil || !found || port != 8080 {
		t.Errorf("spec.a2a.port = %v found=%v err=%v", port, found, err)
	}
}

func TestBuildA2ABackend_RequiresHost(t *testing.T) {
	if _, err := BuildA2ABackend("default", "my-agent", "", 8080); err == nil {
		t.Error("expected an error for an empty host")
	}
}

func TestBuildA2ARoute(t *testing.T) {
	u, err := BuildA2ARoute("agentidp-gateway", "agentidp-system", "default", "my-agent", "/", 8080)
	if err != nil {
		t.Fatalf("BuildA2ARoute: %v", err)
	}
	if got := u.GroupVersionKind(); got != HTTPRouteGVK {
		t.Errorf("GVK = %v, want %v", got, HTTPRouteGVK)
	}
	if got := u.GetName(); got != "my-agent-a2a" {
		t.Errorf("name = %q, want my-agent-a2a", got)
	}
	if got := u.GetNamespace(); got != "default" {
		t.Errorf("namespace = %q, want default", got)
	}

	parentRefs, found, err := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	if err != nil || !found || len(parentRefs) != 1 {
		t.Fatalf("spec.parentRefs = %v found=%v err=%v", parentRefs, found, err)
	}
	parentRef := parentRefs[0].(map[string]any)
	if parentRef["name"] != "agentidp-gateway" || parentRef["namespace"] != "agentidp-system" {
		t.Errorf("parentRef = %#v", parentRef)
	}

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	matches := rule["matches"].([]any)
	match := matches[0].(map[string]any)
	path := match["path"].(map[string]any)
	if path["value"] != "/a2a/default/my-agent" {
		t.Errorf("path.value = %v, want /a2a/default/my-agent", path["value"])
	}

	filters := rule["filters"].([]any)
	filter := filters[0].(map[string]any)
	if filter["type"] != "URLRewrite" {
		t.Errorf("filter type = %v, want URLRewrite", filter["type"])
	}
	rewrite := filter["urlRewrite"].(map[string]any)
	rewritePath := rewrite["path"].(map[string]any)
	if rewritePath["type"] != "ReplacePrefixMatch" || rewritePath["replacePrefixMatch"] != "/" {
		t.Errorf("urlRewrite.path = %#v", rewritePath)
	}

	backendRefs := rule["backendRefs"].([]any)
	backendRef := backendRefs[0].(map[string]any)
	if backendRef["group"] != Group || backendRef["kind"] != "AgentgatewayBackend" || backendRef["name"] != "my-agent-a2a" {
		t.Errorf("backendRef = %#v", backendRef)
	}
	if backendRef["port"] != int64(8080) {
		t.Errorf("backendRef.port = %v, want 8080", backendRef["port"])
	}
}

func TestBuildA2ARoute_OmitsParentNamespaceWhenSameAsRoute(t *testing.T) {
	u, err := BuildA2ARoute("agentidp-gateway", "default", "default", "my-agent", "/", 8080)
	if err != nil {
		t.Fatalf("BuildA2ARoute: %v", err)
	}
	parentRefs, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	parentRef := parentRefs[0].(map[string]any)
	if _, present := parentRef["namespace"]; present {
		t.Errorf("parentRef = %#v, want no namespace field when it matches the route's own namespace", parentRef)
	}
}

func TestEndpoint(t *testing.T) {
	got := Endpoint("agentidp-gateway", "agentidp-system", "default", "my-agent")
	want := "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/my-agent/"
	if got != want {
		t.Errorf("Endpoint = %q, want %q", got, want)
	}
}

func TestBackendAccepted(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "Accepted", "status": "True", "message": ""},
			},
		},
	}}
	ok, msg := BackendAccepted(u)
	if !ok {
		t.Errorf("BackendAccepted = false (%q), want true", msg)
	}
}

func TestRouteAccepted(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{
			"parents": []any{
				map[string]any{
					"conditions": []any{
						map[string]any{"type": "Accepted", "status": "True", "message": ""},
					},
				},
			},
		},
	}}
	ok, msg := RouteAccepted(u)
	if !ok {
		t.Errorf("RouteAccepted = false (%q), want true", msg)
	}
}

func TestMCPPath(t *testing.T) {
	if got := MCPPath("default", "mock-mcp-tool"); got != "/mcp/default/mock-mcp-tool" {
		t.Errorf("MCPPath = %q, want /mcp/default/mock-mcp-tool", got)
	}
}

func TestBuildMCPBackend(t *testing.T) {
	u, err := BuildMCPBackend("default", "mock-mcp-tool", "mock-mcp", "mock-mcp", 8080)
	if err != nil {
		t.Fatalf("BuildMCPBackend: %v", err)
	}
	if got := u.GetName(); got != "mock-mcp-tool-mcp" {
		t.Errorf("name = %q, want mock-mcp-tool-mcp", got)
	}
	targets, found, err := unstructured.NestedSlice(u.Object, "spec", "mcp", "targets")
	if err != nil || !found || len(targets) != 1 {
		t.Fatalf("spec.mcp.targets = %v found=%v err=%v", targets, found, err)
	}
	target := targets[0].(map[string]any)
	if target["name"] != "mock-mcp" {
		t.Errorf("target name = %v, want mock-mcp", target["name"])
	}
	static := target["static"].(map[string]any)
	backendRef := static["backendRef"].(map[string]any)
	if backendRef["name"] != "mock-mcp" {
		t.Errorf("backendRef.name = %v, want mock-mcp", backendRef["name"])
	}
	if static["port"] != int64(8080) {
		t.Errorf("static.port = %v, want 8080", static["port"])
	}
}

func TestBuildMCPBackend_RequiresServiceName(t *testing.T) {
	if _, err := BuildMCPBackend("default", "tool", "target", "", 8080); err == nil {
		t.Error("expected an error for an empty serviceName")
	}
}

func TestBuildMCPRoute(t *testing.T) {
	u, err := BuildMCPRoute("agentidp-gateway", "agentidp-system", "default", "mock-mcp-tool", 8080)
	if err != nil {
		t.Fatalf("BuildMCPRoute: %v", err)
	}
	if got := u.GetName(); got != "mock-mcp-tool-mcp" {
		t.Errorf("name = %q, want mock-mcp-tool-mcp", got)
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	backendRefs := rule["backendRefs"].([]any)
	backendRef := backendRefs[0].(map[string]any)
	if backendRef["name"] != "mock-mcp-tool-mcp" {
		t.Errorf("backendRef.name = %v, want mock-mcp-tool-mcp", backendRef["name"])
	}
}

func TestRouteAccepted_NoParents(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	if ok, _ := RouteAccepted(u); ok {
		t.Error("RouteAccepted = true for an object with no status.parents, want false")
	}
}

func TestBuildSpiffeToolObjects(t *testing.T) {
	const serverID = "spiffe://agentidp.dev/ns/agentidp-system/sa/memory-mcp"
	backend, policy, route, err := BuildSpiffeToolObjects("agentidp-gateway", "agentidp-system", "team-a", "mem",
		"memory-mcp.agentidp-system.svc.cluster.local", 8443, "/mcp/team-a/notes", serverID)
	if err != nil {
		t.Fatalf("BuildSpiffeToolObjects: %v", err)
	}
	for _, u := range []*unstructured.Unstructured{backend, policy, route} {
		if u.GetName() != "tb-mem-spiffe" || u.GetNamespace() != "team-a" {
			t.Errorf("%s: name/namespace = %s/%s, want team-a/tb-mem-spiffe", u.GetKind(), u.GetNamespace(), u.GetName())
		}
	}

	host, _, _ := unstructured.NestedString(backend.Object, "spec", "static", "host")
	if host != "memory-mcp.agentidp-system.svc.cluster.local" {
		t.Errorf("backend spec.static.host = %q", host)
	}

	src, _, _ := unstructured.NestedString(policy.Object, "spec", "backend", "tls", "certificateSource")
	if src != "SPIFFE" {
		t.Errorf("policy certificateSource = %q, want SPIFFE", src)
	}
	sans, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "backend", "tls", "verifySubjectAltNames")
	if len(sans) != 1 || sans[0] != serverID {
		t.Errorf("policy verifySubjectAltNames = %v, want [%s]", sans, serverID)
	}
	targets, _, _ := unstructured.NestedSlice(policy.Object, "spec", "targetRefs")
	if len(targets) != 1 || targets[0].(map[string]any)["kind"] != kindAgentgatewayBackend ||
		targets[0].(map[string]any)["name"] != "tb-mem-spiffe" {
		t.Errorf("policy targetRefs = %v", targets)
	}

	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	match := rule["matches"].([]any)[0].(map[string]any)["path"].(map[string]any)
	if match["value"] != "/tools/team-a/mem" {
		t.Errorf("route match = %v, want /tools/team-a/mem", match["value"])
	}
	rewrite := rule["filters"].([]any)[0].(map[string]any)["urlRewrite"].(map[string]any)["path"].(map[string]any)
	if rewrite["replacePrefixMatch"] != "/mcp/team-a/notes" {
		t.Errorf("route rewrite = %v, want /mcp/team-a/notes", rewrite["replacePrefixMatch"])
	}
	parent := route.Object["spec"].(map[string]any)["parentRefs"].([]any)[0].(map[string]any)
	if parent["namespace"] != "agentidp-system" {
		t.Errorf("route parentRef namespace = %v, want agentidp-system", parent["namespace"])
	}
}

func TestBuildSpiffeToolObjects_Validation(t *testing.T) {
	cases := map[string]func() error{
		"no gateway": func() error {
			_, _, _, err := BuildSpiffeToolObjects("", "gw-ns", "ns", "b", "h", 8443, "/", "spiffe://td/x")
			return err
		},
		"no port": func() error {
			_, _, _, err := BuildSpiffeToolObjects("gw", "gw-ns", "ns", "b", "h", 0, "/", "spiffe://td/x")
			return err
		},
		"no serverID": func() error {
			_, _, _, err := BuildSpiffeToolObjects("gw", "gw-ns", "ns", "b", "h", 8443, "/", "")
			return err
		},
	}
	for name, fn := range cases {
		if fn() == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPolicyAttached(t *testing.T) {
	cond := func(typ, status string) any { return map[string]any{"type": typ, "status": status} }
	withAncestors := func(conds ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"ancestors": []any{map[string]any{"conditions": conds}},
		}}}
	}
	if ok, _ := PolicyAttached(&unstructured.Unstructured{Object: map[string]any{}}); ok {
		t.Error("no status: want not attached")
	}
	if ok, _ := PolicyAttached(withAncestors(cond("Accepted", "True"))); ok {
		t.Error("Accepted without Attached: want not attached")
	}
	if ok, _ := PolicyAttached(withAncestors(cond("Accepted", "True"), cond("Attached", "False"))); ok {
		t.Error("Attached=False: want not attached")
	}
	if ok, msg := PolicyAttached(withAncestors(cond("Accepted", "True"), cond("Attached", "True"))); !ok {
		t.Errorf("both True: want attached, got %q", msg)
	}
}
