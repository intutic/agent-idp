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
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
)

// resolvedAgentTool is an intermediate result of resolveAgentTools — carries the fields
// both consumers need (harness_kagent.go's Declarative-agent kagent.tools[] builder wants
// Kind+ToolNames; every consumer wants the harness.ResolvedTool env-shape fields).
type resolvedAgentTool struct {
	harness.ResolvedTool
	Kind      string
	ToolNames []string
}

// resolveAgentTools resolves ma.Spec.Tools against live cluster state: for each entry with
// a ToolBindingRef, the referenced ToolBinding must exist and report Bound=True or the tool
// is silently OMITTED (not an error — the binding may simply not have converged yet; the
// owning ManagedAgent's periodic resync picks it up once it does). For RemoteMCPServer/
// MCPServer-kind tools, the target object's spec.url is read back (best-effort: a read
// failure omits the tool rather than failing the whole reconcile, since one broken tool
// binding should not block every other tool or the agent's own readiness). Service-kind
// tools use ToolSpec.URL directly (no cluster read needed).
//
// Callers filter the result by Kind for their own purposes: harness_kagent.go's Declarative
// path keeps only RemoteMCPServer/MCPServer (kagent-native tools[]); every other harness
// path (BYO-via-kagent, every sandboxed harness) uses the full result as-is, since those
// run their own process and can speak any tool's protocol via env-injected URL+credential.
func resolveAgentTools(ctx context.Context, c client.Client, api kagent.API, ma *platformv1beta1.ManagedAgent) ([]resolvedAgentTool, error) {
	var resolved []resolvedAgentTool

	for _, t := range ma.Spec.Tools {
		var credentialSecret, bindingEndpoint, manualURL string
		if t.ToolBindingRef != "" {
			tb := &platformv1beta1.ToolBinding{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: t.ToolBindingRef}, tb); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("resolving toolBindingRef %q for tool %q: %w", t.ToolBindingRef, t.Name, err)
			}
			if !conditionTrue(tb.Status.Conditions, conditionToolBindingBound) {
				continue
			}
			credentialSecret = tb.Status.CredentialSecret
			bindingEndpoint = tb.Status.Endpoint
			if tb.Spec.UTCP != nil {
				manualURL = tb.Spec.UTCP.ManualURL
			}
		}

		rt := resolvedAgentTool{
			ResolvedTool: harness.ResolvedTool{Name: t.Name, CredentialSecretName: credentialSecret,
				Protocol: harness.ToolProtocolMCP, ToolNames: t.ToolNames},
			Kind:      t.Kind,
			ToolNames: t.ToolNames,
		}

		switch t.Kind {
		case toolRefKindService:
			rt.URL = t.URL
			if bindingEndpoint != "" {
				// credentialSource=spiffe (M21): the tool is only reachable through its
				// gateway route; the direct URL would need an SVID this agent doesn't hold.
				rt.URL = bindingEndpoint
			}
		case toolRefKindUTCP:
			// The harness gets the manual and reads the call templates itself.
			rt.URL = t.URL
			if manualURL != "" {
				rt.URL = manualURL
			}
			rt.Protocol = harness.ToolProtocolUTCP
		case toolRefKindRemoteMCPServer, toolRefKindMCPServer:
			gvk := api.RemoteMCPServerGVK()
			if t.Kind == toolRefKindMCPServer {
				gvk = api.RemoteMCPServerGVK().GroupVersion().WithKind(toolRefKindMCPServer)
			}
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvk)
			if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: t.Name}, u); err != nil {
				continue // best-effort: see doc above
			}
			url, _, _ := unstructured.NestedString(u.Object, "spec", "url")
			rt.URL = url
			if rt.CredentialSecretName == "" {
				rt.CredentialSecretName = headerCredentialSecret(ctx, c, ma.Namespace, u)
			}
		}

		resolved = append(resolved, rt)
	}

	return resolved, nil
}

// headerCredentialSecret returns the Secret a RemoteMCPServer's Authorization header is read
// from, when that Secret also carries the bare token (kagent.BearerHeaderSecretData, which every
// Secret the operator points headersFrom at is) — so a sandboxed harness bound to the same
// server without a ToolBinding, a MemoryBinding's memory-mcp for one, gets the token as
// TOOL_<NAME>_TOKEN. Empty when the server sends no such header.
func headerCredentialSecret(ctx context.Context, c client.Client, namespace string, server *unstructured.Unstructured) string {
	headers, _, _ := unstructured.NestedSlice(server.Object, "spec", "headersFrom")
	for _, h := range headers {
		m, ok := h.(map[string]any)
		if !ok || !strings.EqualFold(fmt.Sprint(m["name"]), kagent.RemoteMCPServerHeaderName) {
			continue
		}
		name, _, _ := unstructured.NestedString(m, "valueFrom", "name")
		typ, _, _ := unstructured.NestedString(m, "valueFrom", "type")
		if name == "" || (typ != "" && typ != "Secret") {
			return ""
		}
		secret := &corev1.Secret{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
			return ""
		}
		if len(secret.Data[kagent.RemoteMCPServerCredentialKey]) == 0 {
			return ""
		}
		return name
	}
	return ""
}

// mcpTools filters resolved to RemoteMCPServer/MCPServer-kind entries and renders each as a
// kagent declarative.tools[] entry — the shape BuildDeclarativeAgent expects.
func mcpTools(resolved []resolvedAgentTool) []map[string]any {
	var out []map[string]any
	for _, rt := range resolved {
		if rt.Kind != toolRefKindRemoteMCPServer && rt.Kind != toolRefKindMCPServer {
			continue
		}
		out = append(out, kagent.BuildMCPServerToolEntry(rt.Name, rt.ToolNames))
	}
	return out
}

// mcpToolsV1alpha3 is mcpTools for an AgentTemplate: only RemoteMCPServer-kind tools are
// admissible there (the CRD refuses any other kind), and kagent hands a runtime -- its own or a
// byo one -- no other, so every other tool is dropped and its name returned for the condition
// message.
func mcpToolsV1alpha3(resolved []resolvedAgentTool) (tools []map[string]any, dropped []string) {
	for _, rt := range resolved {
		if rt.Kind == toolRefKindRemoteMCPServer {
			tools = append(tools, kagent.BuildMCPToolBinding(rt.Name, rt.ToolNames))
			continue
		}
		dropped = append(dropped, rt.Name)
	}
	return tools, dropped
}

// envTools projects resolved down to the plain harness.ResolvedTool slice BuildEnv expects.
func envTools(resolved []resolvedAgentTool) []harness.ResolvedTool {
	out := make([]harness.ResolvedTool, len(resolved))
	for i, rt := range resolved {
		out[i] = rt.ResolvedTool
	}
	return out
}
