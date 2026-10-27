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
	"net"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ExternalTarget is where an External agent (harness.type External) answers, and how the gateway
// talks to it: TLS always, verified against CASecret's ca.crt when set (else the gateway's system
// roots), with SNI when it differs from Host, presenting ClientCertSecret (tls.crt/tls.key) and
// the bearer at BearerSecret/BearerKey when set. Every Secret is in the agent's namespace.
type ExternalTarget struct {
	Host string
	Port int32
	// Path is the agent's A2A path, ending in "/".
	Path             string
	SNI              string
	CASecret         string
	ClientCertSecret string
	BearerSecret     string
	BearerKey        string
}

// ParseExternalURL splits an External agent's https URL into its host (lowercased: host names
// are case-insensitive, and the Gateway API takes only lowercase ones), port (443 when unset)
// and path (ending in "/").
func ParseExternalURL(raw string) (host string, port int32, path string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", 0, "", fmt.Errorf("parsing %q: %w", raw, err)
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return "", 0, "", fmt.Errorf("%q is not an https URL with a host", raw)
	}
	port = 443
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return "", 0, "", fmt.Errorf("%q has an invalid port", raw)
		}
		port = int32(n)
	}
	path = u.EscapedPath()
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}
	return strings.ToLower(u.Hostname()), port, path, nil
}

// BuildExternalBackend renders the AgentgatewayBackend fronting an External agent: the same a2a
// backend every agent gets, carrying its connection policies inline (spec.policies) — TLS and the
// agent's credential belong to the backend itself, so there is no moment when the gateway dials
// the agent without them, as there would be between a backend and a separate policy attaching.
func BuildExternalBackend(namespace, name string, t ExternalTarget) (*unstructured.Unstructured, error) {
	if t.Host == "" || t.Port <= 0 {
		return nil, fmt.Errorf("BuildExternalBackend: host and port must be set")
	}
	if (t.BearerSecret == "") != (t.BearerKey == "") {
		return nil, fmt.Errorf("BuildExternalBackend: a bearer needs both its Secret and its key")
	}
	tls := map[string]any{}
	if t.SNI != "" {
		tls["sni"] = t.SNI
	} else if net.ParseIP(t.Host) == nil {
		tls["sni"] = strings.ToLower(t.Host)
	}
	if t.CASecret != "" {
		tls["caCertificateRefs"] = []any{map[string]any{"kind": "Secret", "name": t.CASecret}}
	}
	if t.ClientCertSecret != "" {
		tls["mtlsCertificateRef"] = []any{map[string]any{"name": t.ClientCertSecret}}
	}
	policies := map[string]any{"tls": tls}
	if t.BearerSecret != "" {
		policies["auth"] = map[string]any{"secretRef": map[string]any{"name": t.BearerSecret, "key": t.BearerKey}}
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(AgentgatewayBackendGVK)
	u.SetName(BackendName(name))
	u.SetNamespace(namespace)
	spec := map[string]any{
		"a2a":      map[string]any{"host": t.Host, "port": int64(t.Port)},
		"policies": policies,
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building AgentgatewayBackend spec: %w", err)
	}
	return u, nil
}

// RewriteHostname adds a hostname rewrite to every rule's URLRewrite filter of a route BuildA2ARoute
// or BuildA2ACardRoute rendered, so a request reaches an External agent with its own Host rather
// than the gateway's.
func RewriteHostname(route *unstructured.Unstructured, host string) error {
	rules, _, err := unstructured.NestedSlice(route.Object, "spec", "rules")
	if err != nil {
		return err
	}
	for _, r := range rules {
		rule, ok := r.(map[string]any)
		if !ok {
			continue
		}
		filters, _ := rule["filters"].([]any)
		for _, f := range filters {
			filter, ok := f.(map[string]any)
			if !ok || filter["type"] != "URLRewrite" {
				continue
			}
			if rewrite, ok := filter["urlRewrite"].(map[string]any); ok {
				rewrite["hostname"] = host
			}
		}
	}
	return unstructured.SetNestedSlice(route.Object, rules, "spec", "rules")
}

// LLMPath is the gateway path prefix the model router is served on (the chart's llm route), for
// External agents with a spec.model: LLMEndpoint is an OpenAI-compatible base URL there.
const LLMPath = "/llm/"

// LLMEndpoint is the model router's base URL on the shared Gateway.
func LLMEndpoint(gatewayName, gatewayNamespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local%sv1", gatewayName, gatewayNamespace, LLMPath)
}

// ModelPath is an External agent's own model endpoint on the gateway, for an agent whose
// GuardrailPolicy governs its model calls (provider intutic-proxy): its guardian, with Intutic's
// proxy beside it, in front of the model router. ModelEndpoint is its OpenAI-compatible base URL.
func ModelPath(namespace, name string) string {
	return fmt.Sprintf("%sagents/%s/%s/", LLMPath, namespace, name)
}

// ModelEndpoint is ModelPath's OpenAI-compatible base URL on the shared Gateway.
func ModelEndpoint(gatewayName, gatewayNamespace, namespace, name string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local%sv1", gatewayName, gatewayNamespace, ModelPath(namespace, name))
}

// ModelRouteName is the HTTPRoute serving ModelPath.
func ModelRouteName(name string) string { return name + "-llm" }

// BuildModelRoute renders the HTTPRoute serving ModelPath(routeNamespace, name) on the shared
// Gateway: the prefix rewritten to "/", forwarded to serviceName (the agent's guardian Service)
// on port. The caller presents the agent's own model key, which the guardian passes on to the
// router, which checks it.
func BuildModelRoute(gatewayName, gatewayNamespace, routeNamespace, name, serviceName string, port int32) (*unstructured.Unstructured, error) {
	if gatewayName == "" {
		return nil, fmt.Errorf("BuildModelRoute: gatewayName must not be empty")
	}
	u, err := buildRewriteRoute(gatewayName, gatewayNamespace, routeNamespace, ModelRouteName(name),
		ModelPath(routeNamespace, name), "/", serviceName, port)
	if err != nil {
		return nil, err
	}
	// A Service, not an AgentgatewayBackend: the guardian speaks plain HTTP.
	refs := []any{map[string]any{"name": serviceName, "port": int64(port)}}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	rule["backendRefs"] = refs
	return u, unstructured.SetNestedSlice(u.Object, rules, "spec", "rules")
}
