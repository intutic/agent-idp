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
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// RemoteMCPServerHeaderName is the HTTP header this adapter injects the brokered
// credential under. kagent's RemoteMCPServer.spec.headersFrom is a fully user-nameable
// header list (the MCP ecosystem has no single standard: bearer tokens, API-key headers,
// and custom scheme headers all appear in the wild) — ToolBinding's schema does not carry
// a per-binding header name, so v1 hardcodes the single most common convention
// ("Authorization") rather than adding schema surface the approved plan didn't call for.
// A future milestone can add ToolBindingSpec.headerName if a real tool needs something
// else; until then this is a documented, honest v1 simplification.
const RemoteMCPServerHeaderName = "Authorization"

// RemoteMCPServerCredentialKey is the data key the projected credential Secret must carry
// — the same "api-key" convention BuildModelConfig uses (see APIKeySecretKey), for
// consistency across every credential-brokering path this adapter touches. It holds the bare
// token: what a sandboxed harness receives as TOOL_<NAME>_TOKEN.
const RemoteMCPServerCredentialKey = APIKeySecretKey

// RemoteMCPServerAuthorizationKey is the data key holding the header value a tool is called
// with, "Bearer <token>" (the Agent Runtime Contract's tool-token presentation). kagent's
// headersFrom copies a Secret value into the header verbatim, with no prefix of its own, so
// every Secret the operator points headersFrom at carries both this key and
// RemoteMCPServerCredentialKey.
const RemoteMCPServerAuthorizationKey = "authorization"

// BearerHeaderSecretData is a credential Secret's data in that convention: the bare token under
// RemoteMCPServerCredentialKey, and "Bearer <token>" under RemoteMCPServerAuthorizationKey.
func BearerHeaderSecretData(token []byte) map[string][]byte {
	return map[string][]byte{
		RemoteMCPServerCredentialKey:    token,
		RemoteMCPServerAuthorizationKey: append([]byte("Bearer "), token...),
	}
}

// BuildRemoteMCPServerCredentialPatch renders the MINIMAL unstructured patch this adapter
// SSA-applies against an EXISTING kagent RemoteMCPServer object named name (in namespace
// ns), claiming ownership of only spec.headersFrom — never url/description/protocol/tls,
// which the RemoteMCPServer's own owner (an admin or a future MCP-catalog milestone)
// manages. This deliberately does not attempt to construct a full RemoteMCPServerSpec:
// ToolBindingSpec carries no URL/description, and RemoteMCPServerSpec requires both — a
// ToolBinding brokers credentials FOR a tool resource that already exists, per its own doc
// comment, rather than provisioning the tool resource itself.
//
// credentialSecretName names an operator-owned Secret in the BearerHeaderSecretData shape; the
// header is read from its RemoteMCPServerAuthorizationKey.
func BuildRemoteMCPServerCredentialPatch(api API, ns, name, credentialSecretName string) (*unstructured.Unstructured, error) {
	if name == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServerCredentialPatch: name must not be empty")
	}
	if credentialSecretName == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServerCredentialPatch: credentialSecretName must not be empty")
	}

	headersFrom := []any{
		map[string]any{
			"name": RemoteMCPServerHeaderName,
			"valueFrom": map[string]any{
				"type": "Secret",
				"name": credentialSecretName,
				"key":  RemoteMCPServerAuthorizationKey,
			},
		},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.RemoteMCPServerGVK())
	u.SetName(name)
	u.SetNamespace(ns)
	if err := unstructured.SetNestedSlice(u.Object, headersFrom, "spec", "headersFrom"); err != nil {
		return nil, fmt.Errorf("building RemoteMCPServer headersFrom patch: %w", err)
	}
	return u, nil
}

// BuildRemoteMCPServer renders a full, minimal RemoteMCPServer object (spec.description,
// spec.url, and headersFrom when headerSecret is set — every other field keeps the CRD's own
// default, e.g. protocol defaults to STREAMABLE_HTTP) for a caller that's genuinely
// PROVISIONING the tool resource itself, not brokering credentials for one that already exists
// the way BuildRemoteMCPServerCredentialPatch's own doc describes. M20's MemoryBindingReconciler
// is this function's one caller: a MemoryBinding's memory-mcp endpoint is deterministic from the
// binding's identity, and headerSecret (in the BearerHeaderSecretData shape) holds the
// per-binding token memory-mcp checks.
func BuildRemoteMCPServer(api API, ns, name, description, url, headerSecret string) (*unstructured.Unstructured, error) {
	if name == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServer: name must not be empty")
	}
	if url == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServer: url must not be empty")
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.RemoteMCPServerGVK())
	u.SetName(name)
	u.SetNamespace(ns)
	spec := map[string]any{
		"description": description,
		"url":         url,
	}
	if headerSecret != "" {
		spec["headersFrom"] = []any{map[string]any{
			"name":      RemoteMCPServerHeaderName,
			"valueFrom": map[string]any{"type": "Secret", "name": headerSecret, "key": RemoteMCPServerAuthorizationKey},
		}}
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building RemoteMCPServer spec: %w", err)
	}
	return u, nil
}

// BuildRemoteMCPServerURLPatch renders the minimal SSA patch a credentialSource=spiffe
// ToolBinding (M21) applies against an EXISTING RemoteMCPServer: spec.url only, pointing it at
// the gateway route that fronts the tool's SPIFFE mTLS upstream. Same "patch one field of an
// object we don't create" shape as BuildRemoteMCPServerCredentialPatch.
func BuildRemoteMCPServerURLPatch(api API, ns, name, url string) (*unstructured.Unstructured, error) {
	if name == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServerURLPatch: name must not be empty")
	}
	if url == "" {
		return nil, fmt.Errorf("BuildRemoteMCPServerURLPatch: url must not be empty")
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.RemoteMCPServerGVK())
	u.SetName(name)
	u.SetNamespace(ns)
	if err := unstructured.SetNestedField(u.Object, url, "spec", "url"); err != nil {
		return nil, fmt.Errorf("building RemoteMCPServer url patch: %w", err)
	}
	return u, nil
}

// RemoteMCPServerAccepted reads the Accepted condition off a live kagent RemoteMCPServer
// object (its printcolumn condition, per the vendored CRD — the same taxonomy shape as
// ModelConfig's Accepted condition).
func RemoteMCPServerAccepted(u *unstructured.Unstructured) (bool, string) {
	return conditionStatus(u, conditionAccepted)
}

// BuildMCPServerToolEntry renders one kagent Agent declarative.tools[] entry of type
// McpServer, referencing toolServerName (a RemoteMCPServer or, once M13's scope widens,
// kmcp MCPServer object — kagent's tools[] schema does not distinguish the two at this
// field). toolNames, when non-empty, restricts which tools that server contributes;
// omitted (nil/empty) means all tools the server exposes.
//
// GOTCHA (found live, kind, Aug 2026): the field is "name" (a standard Kubernetes
// object-reference shape — this package's vendored test/crds/external/kagent-agents.yaml,
// last fetched for M4, documents an older "toolServer: string" shape that no longer matches
// the live v0.9.12 kagent install's actual CRD; server-side apply's typed-patch validation
// rejects unknown fields outright ("field not declared in schema"), which is how this was
// caught rather than silently accepted). Only "name" is set here — apiGroup/namespace/kind
// stay unset (same-namespace RemoteMCPServer is this milestone's only case).
func BuildMCPServerToolEntry(toolServerName string, toolNames []string) map[string]any {
	mcpServer := map[string]any{"name": toolServerName}
	if len(toolNames) > 0 {
		names := make([]any, len(toolNames))
		for i, n := range toolNames {
			names[i] = n
		}
		mcpServer["toolNames"] = names
	}
	return map[string]any{
		"type":      "McpServer",
		"mcpServer": mcpServer,
	}
}
