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

// Package harness holds the AGENTIDP_* env var contract every first-party harness image
// (images/harness-echo, and any future catalog wrapper) expects, shared by every adapter
// that launches a harness container — pkg/kagent's BYO Agent deployment and pkg/sandbox's
// SandboxTemplate podTemplate today; more as later milestones add invocation paths. Kept in
// one place so the contract can't drift between adapters.
package harness

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ResolvedTool is a ManagedAgent.spec.tools[] entry after resolution against live cluster
// state — Bound/CredentialReady already checked, URL already read back from the target
// Service or RemoteMCPServer/MCPServer object. Produced by
// internal/controller.resolveAgentTools; consumed here so pkg/harness itself never needs a
// client.Client (it stays a pure env-shape renderer, matching every other file in this
// package).
type ResolvedTool struct {
	// Name is the tool's local identifier (ToolSpec.Name) — becomes the TOOL_<NAME>_*
	// env var name, uppercased and with non-alphanumeric runs collapsed to "_".
	Name string
	// URL is the tool endpoint (a Service's cluster DNS name, or the url field read back
	// off a RemoteMCPServer/MCPServer object). Empty is valid — an unresolvable URL still
	// gets a credential env var if one exists, and BuildEnv simply omits the _URL entry.
	URL string
	// CredentialSecretName names the Secret (ToolBindingReconciler's projected
	// credential Secret) carrying the tool's brokered credential under
	// kagent.RemoteMCPServerCredentialKey. Empty when the tool has no ToolBindingRef.
	CredentialSecretName string
	// Protocol is emitted as TOOL_<NAME>_PROTOCOL: "utcp" for a UTCP provider (the URL is the
	// manual), "mcp" for every other kind (an MCP server, reached as RemoteMCPServer, MCPServer
	// or a Service URL).
	Protocol string
	// ToolNames, when set, is emitted as TOOL_<NAME>_TOOLS (comma-separated): the only tools of
	// this server or manual the harness may offer its model (ToolSpec.toolNames).
	ToolNames []string
}

// Tool protocols a harness reads from TOOL_<NAME>_PROTOCOL.
const (
	ToolProtocolMCP  = "mcp"
	ToolProtocolUTCP = "utcp"
)

// envVarName derives a TOOL_<NAME>_<suffix> env var name from a tool's local identifier —
// uppercased, with every run of non-alphanumeric characters collapsed to a single
// underscore, so a tool named "customer-search" becomes TOOL_CUSTOMER_SEARCH_URL.
func envVarName(toolName, suffix string) string {
	var b []byte
	prevUnderscore := false
	for _, r := range toolName {
		switch {
		case r >= 'a' && r <= 'z':
			b = append(b, byte(r-'a'+'A'))
			prevUnderscore = false
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b = append(b, byte(r))
			prevUnderscore = false
		default:
			if !prevUnderscore && len(b) > 0 {
				b = append(b, '_')
				prevUnderscore = true
			}
		}
	}
	for len(b) > 0 && b[len(b)-1] == '_' {
		b = b[:len(b)-1]
	}
	return "TOOL_" + string(b) + "_" + suffix
}

// A2AURLEnvVar is the env var a harness image reads to learn its own eventual gateway
// address (M15, D14) — see contract.go's doc for the full protocol this env var supports.
// Callers pass "" when no gateway is configured for this install (see BuildEnv's doc);
// harness-echo falls back to a card with no "url" field in that case, matching its
// pre-M15 behavior.
const A2AURLEnvVar = "AGENTIDP_A2A_URL"

// BuildEnv renders the env contract as the []any-of-{name,value|valueFrom} shape every
// unstructured builder in this codebase uses for a container's env list (matching
// corev1.EnvVar's JSON shape without importing the typed corev1 package, per the
// SSA-discipline unstructured convention — see pkg/kagent's and pkg/sandbox's package
// docs). tools (M13) is nil for the Declarative-via-kagent path, whose MCP tools flow
// through the AgentTemplate's tools[] instead (see pkg/kagent.BuildMCPToolBinding) — env-var tool wiring is only for harnesses that run
// their own process and must speak the tool protocol themselves: sandboxed harnesses of any
// kind, and BYO kagent agents. a2aURL (M15) is the gateway-fronted address this specific
// agent will be reachable at once GatewayReconciler provisions its route — a pure function
// of (gatewayName, gatewayNamespace, ma.Namespace, ma.Name), so callers can compute and
// inject it at harness-build time without waiting for that facet to actually run (see
// gateway.Endpoint). Empty when no gateway is configured.
//
// modelName is the model the harness requests at modelBaseURL — spec.model.model for an
// ExternalAPI agent, its ModelPool's router name (or baseModel on the router-less path) for a
// self-hosted one; the reconciler resolves it (internal/controller/model_target.go).
func BuildEnv(ma *platformv1beta1.ManagedAgent, modelBaseURL, modelName string, tools []ResolvedTool, a2aURL string) []any {
	var env []any
	add := func(name, value string) {
		if value == "" {
			return
		}
		env = append(env, map[string]any{"name": name, "value": value})
	}
	addSecretRef := func(name, secretName, secretKey string) {
		if secretName == "" {
			return
		}
		env = append(env, map[string]any{
			"name": name,
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName, "key": secretKey},
			},
		})
	}
	add("AGENTIDP_MODEL_BASE_URL", modelBaseURL)
	add("AGENTIDP_MODEL_NAME", modelName)
	add("AGENTIDP_SYSTEM_MESSAGE", ma.Spec.Harness.SystemMessage)
	add(A2AURLEnvVar, a2aURL)
	if t := ma.Spec.Harness.TurnTimeoutSeconds; t != nil {
		add(TurnTimeoutEnvVar, strconv.Itoa(int(*t)))
	}
	for _, t := range tools {
		add(envVarName(t.Name, "URL"), t.URL)
		addSecretRef(envVarName(t.Name, "TOKEN"), t.CredentialSecretName, credentialSecretKey)
		add(envVarName(t.Name, "PROTOCOL"), t.Protocol)
		add(envVarName(t.Name, "TOOLS"), strings.Join(t.ToolNames, ","))
	}
	return env
}

// credentialSecretKey matches kagent.RemoteMCPServerCredentialKey — duplicated as a plain
// string constant rather than imported to avoid pkg/harness depending on pkg/kagent (the
// dependency would run the wrong direction: pkg/kagent already imports pkg/harness for this
// exact function). Both must be changed together; see pkg/kagent/remotemcp_builder.go's doc.
const credentialSecretKey = "api-key"

// ProxyEnv routes a harness's outbound tool-call traffic through the guardian egress gateway
// at proxyURL via the conventional HTTP(S)_PROXY variables, which every mainstream HTTP client
// honours, while NO_PROXY keeps in-cluster calls (the model via the guardian, tools by their
// Service names) direct. The pod's NetworkPolicy is what makes the proxy the only way out. A
// tool whose URL names its Service alone (one in the agent's namespace) is listed by name: no
// suffix covers a name without dots, and the gateway would refuse the call.
func ProxyEnv(proxyURL string, tools ...ResolvedTool) []any {
	if proxyURL == "" {
		return nil
	}
	hosts := []string{"localhost", "127.0.0.1", ".svc", ".svc.cluster.local", ".cluster.local"}
	for _, t := range tools {
		u, err := url.Parse(t.URL)
		if host := u.Hostname(); err == nil && host != "" && !strings.Contains(host, ".") && !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	noProxy := strings.Join(hosts, ",")
	return []any{
		map[string]any{"name": "HTTP_PROXY", "value": proxyURL},
		map[string]any{"name": "HTTPS_PROXY", "value": proxyURL},
		map[string]any{"name": "NO_PROXY", "value": noProxy},
	}
}
