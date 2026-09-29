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

// MCP route builders (BuildMCPBackend/BuildMCPRoute) exist and are tested but have no
// reconciler wiring yet (M15 scope: only the A2A traffic-unification path in
// GatewayReconciler is wired) — which ToolBindings/RemoteMCPServers should actually get a
// gateway-fronted MCP route (all of them? only ones an admin opts in?) is a real open
// design question this milestone doesn't answer, not an oversight.
package gateway

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// AgentPath is the gateway-facing path prefix for ma's A2A route — the single unified
// address every ManagedAgent.Status.Endpoint resolves to under the shared Gateway,
// regardless of harness type (kagent-routed, sandboxed, or BYO). BuildA2ARoute's
// URLRewrite filter strips this prefix down to "/" before forwarding, so the per-agent
// backend (see BuildA2ABackend) never has to know about it.
func AgentPath(namespace, name string) string {
	return fmt.Sprintf("/a2a/%s/%s", namespace, name)
}

// BackendName is the deterministic AgentgatewayBackend name for ma — one per agent,
// owned by the same reconciler that creates its HTTPRoute.
func BackendName(name string) string {
	return name + "-a2a"
}

// RouteName is the deterministic HTTPRoute name for ma.
func RouteName(name string) string {
	return name + "-a2a"
}

// BuildA2ABackend renders an AgentgatewayBackend{spec.a2a{host,port}} pointing at ma's own
// per-agent Service — see this package's doc for why that's the target, not
// kagent-controller's shared gateway. host is a fully-qualified in-cluster address (e.g.
// "<agent-name>.<ns>.svc.cluster.local" for a kagent-owned agent, or the sandbox's own
// status.serviceFQDN for a sandboxed one — callers resolve which).
func BuildA2ABackend(namespace, name, host string, port int32) (*unstructured.Unstructured, error) {
	if host == "" {
		return nil, fmt.Errorf("BuildA2ABackend: host must not be empty")
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(AgentgatewayBackendGVK)
	u.SetName(BackendName(name))
	u.SetNamespace(namespace)
	spec := map[string]any{
		"a2a": map[string]any{
			"host": host,
			"port": int64(port),
		},
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building AgentgatewayBackend spec: %w", err)
	}
	return u, nil
}

// BuildA2ARoute renders an HTTPRoute matching AgentPath(namespace, name) on the shared
// Gateway (gatewayName, in gatewayNamespace), rewriting the matched path to rewriteTo — "/"
// for an agent served where the backend points, or the session router's path for the agent
// when the router translates for it — before forwarding to the AgentgatewayBackend
// BuildA2ABackend built (backendPort mirrors the backend's own spec.a2a.port — HTTPRoute
// backendRefs always carry a port even when the referenced object is a non-Service kind).
func BuildA2ARoute(gatewayName, gatewayNamespace, routeNamespace, name, rewriteTo string, backendPort int32) (*unstructured.Unstructured, error) {
	if gatewayName == "" {
		return nil, fmt.Errorf("BuildA2ARoute: gatewayName must not be empty")
	}
	return buildRewriteRoute(gatewayName, gatewayNamespace, routeNamespace, RouteName(name),
		AgentPath(routeNamespace, name), rewriteTo, BackendName(name), backendPort)
}

// Endpoint returns the gateway-fronted URL ManagedAgent.Status.Endpoint is set to for every
// harness type once M15's traffic plane is enabled — the single unified address D14 calls
// for, replacing the previous two-shape split between kagent's A2A gateway URL and a
// sandboxed agent's direct Service URL.
func Endpoint(gatewayName, gatewayNamespace, agentNamespace, agentName string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local%s/", gatewayName, gatewayNamespace, AgentPath(agentNamespace, agentName))
}

// BackendAccepted reads the Accepted condition off a live AgentgatewayBackend.
func BackendAccepted(u *unstructured.Unstructured) (bool, string) {
	return conditionStatus(u, conditionAccepted)
}

// RouteAccepted reads the parents[0].conditions Accepted condition off a live HTTPRoute —
// HTTPRoute's status is per-parentRef (a route can attach to multiple Gateways), but this
// package only ever sets one parentRef (BuildA2ARoute), so the first entry is authoritative.
func RouteAccepted(u *unstructured.Unstructured) (bool, string) {
	parents, found, err := unstructured.NestedSlice(u.Object, "status", "parents")
	if err != nil || !found || len(parents) == 0 {
		return false, "no status.parents found"
	}
	parent, ok := parents[0].(map[string]any)
	if !ok {
		return false, "status.parents[0] malformed"
	}
	conditions, ok := parent["conditions"].([]any)
	if !ok {
		return false, "status.parents[0].conditions missing"
	}
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok || cm["type"] != conditionAccepted {
			continue
		}
		status, _ := cm["status"].(string)
		message, _ := cm["message"].(string)
		return status == string(metav1.ConditionTrue), message
	}
	return false, "Accepted condition not present"
}

// MCPPath is the gateway-facing path prefix for a tool's MCP route, fronting one of M13's
// RemoteMCPServers. Mirrors AgentPath's shape.
func MCPPath(namespace, name string) string {
	return fmt.Sprintf("/mcp/%s/%s", namespace, name)
}

// MCPBackendName/MCPRouteName are the deterministic AgentgatewayBackend/HTTPRoute names
// for a gateway-fronted MCP tool.
func MCPBackendName(name string) string { return name + "-mcp" }
func MCPRouteName(name string) string   { return name + "-mcp" }

// BuildMCPBackend renders an AgentgatewayBackend{spec.mcp.targets[0].static.backendRef}
// fronting an existing in-cluster Service (a mock-mcp/RemoteMCPServer-backed Service, or
// any Service-kind tool) — the "static... backendRef" shape the schema itself recommends
// for in-cluster Services over a bare host string (see AgentgatewayBackend's CRD doc:
// "When connecting to in-cluster Service resources, it is recommended to use backendRef").
// targetName is the MCP target's own name (distinct from the AgentgatewayBackend's own
// name), referenced by any AgentgatewayPolicy scoping itself to one target via
// targetRefs[].sectionName — this package doesn't build those, so a caller only needs it
// to be a valid, stable identifier.
func BuildMCPBackend(namespace, name, targetName, serviceName string, port int32) (*unstructured.Unstructured, error) {
	if serviceName == "" {
		return nil, fmt.Errorf("BuildMCPBackend: serviceName must not be empty")
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(AgentgatewayBackendGVK)
	u.SetName(MCPBackendName(name))
	u.SetNamespace(namespace)
	spec := map[string]any{
		"mcp": map[string]any{
			"targets": []any{
				map[string]any{
					"name": targetName,
					"static": map[string]any{
						"backendRef": map[string]any{"name": serviceName},
						"port":       int64(port),
					},
				},
			},
		},
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building AgentgatewayBackend spec: %w", err)
	}
	return u, nil
}

// BuildMCPRoute renders an HTTPRoute matching MCPPath(namespace, name) on the shared
// Gateway, rewritten down to "/" before forwarding to the AgentgatewayBackend
// BuildMCPBackend built — mirrors BuildA2ARoute exactly (same URLRewrite-to-root shape),
// see that function's doc.
func BuildMCPRoute(gatewayName, gatewayNamespace, routeNamespace, name string, backendPort int32) (*unstructured.Unstructured, error) {
	if gatewayName == "" {
		return nil, fmt.Errorf("BuildMCPRoute: gatewayName must not be empty")
	}
	return buildRewriteRoute(gatewayName, gatewayNamespace, routeNamespace, MCPRouteName(name),
		MCPPath(routeNamespace, name), "/", MCPBackendName(name), backendPort)
}

// buildRewriteRoute renders the one HTTPRoute shape every builder here uses: a single
// PathPrefix match on pathPrefix, a URLRewrite replacing that prefix with rewriteTo, and one
// AgentgatewayBackend backendRef — attached to the shared Gateway (parentRef namespace set
// only when it differs from the route's own).
func buildRewriteRoute(
	gatewayName, gatewayNamespace, routeNamespace, routeName, pathPrefix, rewriteTo, backendName string,
	backendPort int32,
) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(HTTPRouteGVK)
	u.SetName(routeName)
	u.SetNamespace(routeNamespace)

	parentRef := map[string]any{"name": gatewayName}
	if gatewayNamespace != "" && gatewayNamespace != routeNamespace {
		parentRef["namespace"] = gatewayNamespace
	}
	rule := map[string]any{
		"matches": []any{
			map[string]any{"path": map[string]any{"type": "PathPrefix", "value": pathPrefix}},
		},
		"filters": []any{
			map[string]any{
				"type": "URLRewrite",
				"urlRewrite": map[string]any{
					"path": map[string]any{"type": "ReplacePrefixMatch", "replacePrefixMatch": rewriteTo},
				},
			},
		},
		"backendRefs": []any{
			map[string]any{"group": Group, "kind": kindAgentgatewayBackend, "name": backendName, "port": int64(backendPort)},
		},
	}
	spec := map[string]any{
		"parentRefs": []any{parentRef},
		"rules":      []any{rule},
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building HTTPRoute spec: %w", err)
	}
	return u, nil
}

func conditionStatus(u *unstructured.Unstructured, condType string) (bool, string) {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return false, "no status.conditions found"
	}
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok || cm["type"] != condType {
			continue
		}
		status, _ := cm["status"].(string)
		message, _ := cm["message"].(string)
		return status == string(metav1.ConditionTrue), message
	}
	return false, fmt.Sprintf("condition %q not present", condType)
}

// ToolPath is the gateway-facing path a credentialSource=spiffe ToolBinding's tool is
// reachable at (M21). Distinct from MCPPath's "/mcp/" prefix so the two route families can
// never collide on the shared Gateway.
func ToolPath(namespace, name string) string {
	return fmt.Sprintf("/tools/%s/%s", namespace, name)
}

// SpiffeToolName is the deterministic name shared by the AgentgatewayBackend, the
// AgentgatewayPolicy, and the HTTPRoute a credentialSource=spiffe ToolBinding owns.
func SpiffeToolName(bindingName string) string { return "tb-" + bindingName + "-spiffe" }

// ToolEndpoint is the gateway URL ToolPath resolves to — what a spiffe ToolBinding publishes
// as status.endpoint.
func ToolEndpoint(gatewayName, gatewayNamespace, namespace, bindingName string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local%s", gatewayName, gatewayNamespace, ToolPath(namespace, bindingName))
}

// BuildSpiffeToolObjects renders the three objects that front a SPIFFE mTLS upstream tool on
// the shared Gateway (M21):
//   - an AgentgatewayBackend{spec.static{host,port}} — a plain L7 backend, not the MCP-aware
//     "mcp" type: the gateway only needs to proxy bytes, and the MCP multiplexer would
//     rewrite tool names and session handling the tool's own clients don't expect;
//   - an AgentgatewayPolicy targeting that backend with
//     backend.tls{certificateSource: SPIFFE, verifySubjectAltNames: [serverID]} — the gateway
//     presents its own X.509-SVID (from AgentgatewayParameters.spec.spiffe) and refuses an
//     upstream whose SVID doesn't carry serverID;
//   - an HTTPRoute matching ToolPath(namespace, bindingName), rewriting that prefix to
//     upstreamPath before forwarding.
func BuildSpiffeToolObjects(
	gatewayName, gatewayNamespace, namespace, bindingName, host string, port int32, upstreamPath, serverID string,
) (backend, policy, route *unstructured.Unstructured, err error) {
	switch {
	case gatewayName == "":
		return nil, nil, nil, fmt.Errorf("BuildSpiffeToolObjects: gatewayName must not be empty")
	case host == "" || port <= 0:
		return nil, nil, nil, fmt.Errorf("BuildSpiffeToolObjects: host and port must be set")
	case serverID == "":
		return nil, nil, nil, fmt.Errorf("BuildSpiffeToolObjects: serverID must not be empty")
	}
	if upstreamPath == "" {
		upstreamPath = "/"
	}
	name := SpiffeToolName(bindingName)

	backend = &unstructured.Unstructured{}
	backend.SetGroupVersionKind(AgentgatewayBackendGVK)
	backend.SetName(name)
	backend.SetNamespace(namespace)
	if err := unstructured.SetNestedMap(backend.Object, map[string]any{
		"static": map[string]any{"host": host, "port": int64(port)},
	}, "spec"); err != nil {
		return nil, nil, nil, fmt.Errorf("building AgentgatewayBackend spec: %w", err)
	}

	policy = &unstructured.Unstructured{}
	policy.SetGroupVersionKind(AgentgatewayPolicyGVK)
	policy.SetName(name)
	policy.SetNamespace(namespace)
	if err := unstructured.SetNestedMap(policy.Object, map[string]any{
		"targetRefs": []any{
			map[string]any{"group": Group, "kind": kindAgentgatewayBackend, "name": name},
		},
		"backend": map[string]any{
			"tls": map[string]any{
				"certificateSource":     "SPIFFE",
				"verifySubjectAltNames": []any{serverID},
			},
		},
	}, "spec"); err != nil {
		return nil, nil, nil, fmt.Errorf("building AgentgatewayPolicy spec: %w", err)
	}

	route, err = buildRewriteRoute(gatewayName, gatewayNamespace, namespace, name,
		ToolPath(namespace, bindingName), upstreamPath, name, port)
	if err != nil {
		return nil, nil, nil, err
	}

	return backend, policy, route, nil
}

// PolicyAttached reads an AgentgatewayPolicy's per-ancestor Accepted and Attached conditions
// (status.ancestors[].conditions) — both must be True on every ancestor. A backend TLS policy
// that isn't attached means the gateway would dial the upstream without SPIFFE, so callers
// must not report the tool ready until this holds.
func PolicyAttached(u *unstructured.Unstructured) (bool, string) {
	ancestors, found, err := unstructured.NestedSlice(u.Object, "status", "ancestors")
	if err != nil || !found || len(ancestors) == 0 {
		return false, "no status.ancestors found"
	}
	for _, a := range ancestors {
		am, ok := a.(map[string]any)
		if !ok {
			return false, "status.ancestors entry malformed"
		}
		for _, want := range []string{conditionAccepted, "Attached"} {
			ok, msg := conditionStatus(&unstructured.Unstructured{Object: map[string]any{"status": am}}, want)
			if !ok {
				return false, msg
			}
		}
	}
	return true, ""
}
