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
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Inbound authentication (P7): every agent's A2A route requires a JWT from an issuer the
// platform trusts. The policy attaches to the agent's own HTTPRoute, not the Gateway, because
// the same Gateway carries the tool routes (MCPPath, ToolPath) that sandboxed harnesses call
// with their tools' own credentials. agentgateway validates the token (a missing or invalid
// one is a 401), removes it before the request goes upstream, and exposes its claims to the
// ext-proc hook through the extProc policy's metadataContext. An agent's card stays anonymous:
// CardRouteName's route matches only a GET of the well-known card paths, and carries no policy.

// DefaultAudience is the audience a workload requests its projected service-account token for
// when it calls the gateway (the operator's GATEWAY_AUTH_AUDIENCE, unless set otherwise).
const DefaultAudience = "agentidp-gateway"

// JWTProvider is one issuer whose tokens the gateway accepts from callers.
type JWTProvider struct {
	// Issuer is the token's iss claim, exactly.
	Issuer string `json:"issuer"`
	// Audiences are the aud values accepted; one must match.
	Audiences []string `json:"audiences"`
	// JWKSURL is where agentgateway's controller fetches the issuer's signing keys.
	JWKSURL string `json:"jwksURL"`
}

// jwksCacheDuration is how long agentgateway keeps fetched keys (its minimum is 5m).
const jwksCacheDuration = "5m"

// CardPaths are the well-known agent card locations under an agent's path (the current A2A
// name and the pre-0.3 one clients still request) — anonymous by design, so any client can
// discover an agent before it has a token.
var CardPaths = []string{"/.well-known/agent-card.json", "/.well-known/agent.json"}

// AuthPolicyName is the AgentgatewayPolicy requiring a caller's JWT on ma's A2A route.
func AuthPolicyName(name string) string { return name + "-a2a-auth" }

// CardRouteName is the HTTPRoute serving ma's card without authentication.
func CardRouteName(name string) string { return name + "-a2a-card" }

// BuildA2AAuthPolicy renders the AgentgatewayPolicy that requires a valid JWT from one of
// providers on the agent's A2A route (RouteName(name)).
func BuildA2AAuthPolicy(namespace, name string, providers []JWTProvider) (*unstructured.Unstructured, error) {
	if len(providers) == 0 {
		return nil, fmt.Errorf("BuildA2AAuthPolicy: no JWT providers")
	}
	ps := make([]any, 0, len(providers))
	for _, p := range providers {
		if p.Issuer == "" || p.JWKSURL == "" || len(p.Audiences) == 0 {
			return nil, fmt.Errorf("BuildA2AAuthPolicy: provider %q needs an issuer, audiences and a JWKS URL", p.Issuer)
		}
		ps = append(ps, map[string]any{
			"issuer":    p.Issuer,
			"audiences": stringsToAny(p.Audiences),
			"jwks":      map[string]any{"remote": map[string]any{"url": p.JWKSURL, "cacheDuration": jwksCacheDuration}},
		})
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(AgentgatewayPolicyGVK)
	u.SetName(AuthPolicyName(name))
	u.SetNamespace(namespace)
	if err := unstructured.SetNestedMap(u.Object, map[string]any{
		"targetRefs": []any{map[string]any{"group": GatewayAPIGroup, "kind": "HTTPRoute", "name": RouteName(name)}},
		"traffic": map[string]any{
			"jwtAuthentication": map[string]any{"mode": "Strict", "providers": ps},
		},
	}, "spec"); err != nil {
		return nil, fmt.Errorf("building AgentgatewayPolicy spec: %w", err)
	}
	return u, nil
}

// BuildA2ACardRoute renders the HTTPRoute that answers a GET of ma's card at CardPaths without
// the A2A route's authentication. Its exact matches are more specific than the A2A route's
// prefix, so they win; every other request (a POST to the same path included) takes the A2A
// route. Each path is rewritten under rewriteTo, as the A2A route rewrites its prefix. The
// ext-proc hook answers card requests from the agent's AgentCard, so the upstream sees one only
// when that hook is down.
func BuildA2ACardRoute(gatewayName, gatewayNamespace, routeNamespace, name, rewriteTo string, backendPort int32) (*unstructured.Unstructured, error) {
	if gatewayName == "" {
		return nil, fmt.Errorf("BuildA2ACardRoute: gatewayName must not be empty")
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(HTTPRouteGVK)
	u.SetName(CardRouteName(name))
	u.SetNamespace(routeNamespace)
	parentRef := map[string]any{"name": gatewayName}
	if gatewayNamespace != "" && gatewayNamespace != routeNamespace {
		parentRef["namespace"] = gatewayNamespace
	}
	rules := make([]any, 0, len(CardPaths))
	for _, p := range CardPaths {
		rules = append(rules, map[string]any{
			"matches": []any{map[string]any{
				"path":   map[string]any{"type": "Exact", "value": AgentPath(routeNamespace, name) + p},
				"method": "GET",
			}},
			"filters": []any{map[string]any{
				"type": "URLRewrite",
				"urlRewrite": map[string]any{
					"path": map[string]any{"type": "ReplaceFullPath", "replaceFullPath": strings.TrimSuffix(rewriteTo, "/") + p},
				},
			}},
			"backendRefs": []any{
				map[string]any{"group": Group, "kind": kindAgentgatewayBackend, "name": BackendName(name), "port": int64(backendPort)},
			},
		})
	}
	if err := unstructured.SetNestedMap(u.Object, map[string]any{"parentRefs": []any{parentRef}, "rules": rules}, "spec"); err != nil {
		return nil, fmt.Errorf("building HTTPRoute spec: %w", err)
	}
	return u, nil
}

// DropBackends removes every backendRef from an HTTPRoute BuildA2ARoute rendered, so the route
// exists — for a policy to attach to — but forwards nothing until its policy is in place.
func DropBackends(route *unstructured.Unstructured) {
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	for _, r := range rules {
		if rule, ok := r.(map[string]any); ok {
			delete(rule, "backendRefs")
		}
	}
	_ = unstructured.SetNestedSlice(route.Object, rules, "spec", "rules")
}

func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
