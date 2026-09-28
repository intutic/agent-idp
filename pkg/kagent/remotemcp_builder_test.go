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

package kagent

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestBuildRemoteMCPServerCredentialPatch(t *testing.T) {
	u, err := BuildRemoteMCPServerCredentialPatch(V1alpha2, "default", "mock-mcp-tool", "tb-binding-cred")
	if err != nil {
		t.Fatalf("BuildRemoteMCPServerCredentialPatch: %v", err)
	}
	if got := u.GroupVersionKind(); got != RemoteMCPServerGVK {
		t.Errorf("GVK = %v, want %v", got, RemoteMCPServerGVK)
	}
	if got := u.GetName(); got != "mock-mcp-tool" {
		t.Errorf("name = %q, want mock-mcp-tool", got)
	}

	headersFrom, found, err := unstructured.NestedSlice(u.Object, "spec", "headersFrom")
	if err != nil || !found {
		t.Fatalf("spec.headersFrom missing: found=%v err=%v", found, err)
	}
	if len(headersFrom) != 1 {
		t.Fatalf("headersFrom has %d entries, want 1", len(headersFrom))
	}
	entry := headersFrom[0].(map[string]any)
	if entry["name"] != RemoteMCPServerHeaderName {
		t.Errorf("header name = %v, want %v", entry["name"], RemoteMCPServerHeaderName)
	}
	valueFrom := entry["valueFrom"].(map[string]any)
	if valueFrom["name"] != "tb-binding-cred" || valueFrom["key"] != RemoteMCPServerAuthorizationKey || valueFrom["type"] != "Secret" {
		t.Errorf("valueFrom = %#v, want name=tb-binding-cred key=%s type=Secret", valueFrom, RemoteMCPServerAuthorizationKey)
	}

	// This must NOT set url/description/protocol/tls — those belong to whoever created the
	// RemoteMCPServer (see the function's own doc); only headersFrom is this adapter's field.
	if _, found, _ := unstructured.NestedString(u.Object, "spec", "url"); found {
		t.Error("patch must not set spec.url — this adapter only claims spec.headersFrom")
	}
}

func TestBuildRemoteMCPServerCredentialPatch_RequiresArgs(t *testing.T) {
	if _, err := BuildRemoteMCPServerCredentialPatch(V1alpha2, "default", "", "cred"); err == nil {
		t.Error("expected an error for an empty name")
	}
	if _, err := BuildRemoteMCPServerCredentialPatch(V1alpha2, "default", "tool", ""); err == nil {
		t.Error("expected an error for an empty credentialSecretName")
	}
}

func TestBuildMCPServerToolEntry(t *testing.T) {
	// GOTCHA regression guard (found live, kind, Aug 2026): kagent's real Agent CRD schema
	// uses mcpServer.name — a plain "toolServer" field was rejected outright by server-side
	// apply's typed-patch schema validation ("field not declared in schema"). This test
	// pins the shape so a future edit can't silently reintroduce the wrong field name.
	entry := BuildMCPServerToolEntry("mock-mcp-tool", nil)
	if entry["type"] != "McpServer" {
		t.Errorf("type = %v, want McpServer", entry["type"])
	}
	mcpServer, ok := entry["mcpServer"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServer field missing or wrong type: %#v", entry)
	}
	if mcpServer["name"] != "mock-mcp-tool" {
		t.Errorf(`mcpServer["name"] = %v, want "mock-mcp-tool" (NOT "toolServer" — see GOTCHA comment)`, mcpServer["name"])
	}
	if _, present := mcpServer["toolServer"]; present {
		t.Error(`mcpServer["toolServer"] must not be set — the real kagent CRD has no such field`)
	}
	if _, present := mcpServer["toolNames"]; present {
		t.Error("toolNames must be omitted when the caller passes nil/empty")
	}
}

func TestBuildMCPServerToolEntry_WithToolNames(t *testing.T) {
	entry := BuildMCPServerToolEntry("mock-mcp-tool", []string{"echo", "search"})
	mcpServer := entry["mcpServer"].(map[string]any)
	names, ok := mcpServer["toolNames"].([]any)
	if !ok || len(names) != 2 || names[0] != "echo" || names[1] != "search" {
		t.Errorf("toolNames = %#v, want [echo search]", mcpServer["toolNames"])
	}
}

func TestBuildRemoteMCPServerURLPatch(t *testing.T) {
	const url = "http://agentidp-gateway.agentidp-system.svc.cluster.local/tools/default/b"
	u, err := BuildRemoteMCPServerURLPatch(V1alpha2, "default", "tool", url)
	if err != nil {
		t.Fatalf("BuildRemoteMCPServerURLPatch: %v", err)
	}
	spec := u.Object["spec"].(map[string]any)
	if len(spec) != 1 || spec["url"] != url {
		t.Errorf("spec = %v, want exactly {url: %s}", spec, url)
	}
	if _, err := BuildRemoteMCPServerURLPatch(V1alpha2, "default", "tool", ""); err == nil {
		t.Error("expected an error for an empty url")
	}
}

func TestBearerHeaderSecretData(t *testing.T) {
	d := BearerHeaderSecretData([]byte("s3cr3t"))
	if string(d[RemoteMCPServerCredentialKey]) != "s3cr3t" || string(d[RemoteMCPServerAuthorizationKey]) != "Bearer s3cr3t" {
		t.Errorf("data = %q", d)
	}
}

func TestBuildRemoteMCPServer_HeaderSecret(t *testing.T) {
	u, err := BuildRemoteMCPServer(V1alpha2, "team-a", "notes-memory-mcp", "memory", "http://memory-mcp/mcp/team-a/notes", "notes-memory-mcp-token")
	if err != nil {
		t.Fatal(err)
	}
	headers, _, _ := unstructured.NestedSlice(u.Object, "spec", "headersFrom")
	if len(headers) != 1 {
		t.Fatalf("headersFrom = %v", headers)
	}
	vf := headers[0].(map[string]any)["valueFrom"].(map[string]any)
	if vf["name"] != "notes-memory-mcp-token" || vf["key"] != RemoteMCPServerAuthorizationKey {
		t.Errorf("valueFrom = %v", vf)
	}
	u, _ = BuildRemoteMCPServer(V1alpha2, "team-a", "plain", "d", "http://x", "")
	if _, found, _ := unstructured.NestedSlice(u.Object, "spec", "headersFrom"); found {
		t.Error("no header Secret must mean no headersFrom")
	}
}
