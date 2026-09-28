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
	"net"
	"net/url"
	"strconv"
	"strings"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
)

const dnsPort = int64(53)

// namespaceMetadataNameLabel is the built-in label every namespace carries since
// Kubernetes 1.21 (kubernetes.io/metadata.name = the namespace's own name), used here
// instead of requiring operators to hand-label target namespaces for the pinholes below.
const namespaceMetadataNameLabel = "kubernetes.io/metadata.name"

// jsonKeyNamespaceSelector/jsonKeyMatchLabels are the NetworkPolicyPeer JSON keys every
// rule below builds a selector under.
const (
	jsonKeyNamespaceSelector = "namespaceSelector"
	jsonKeyMatchLabels       = "matchLabels"
)

// kubeSystemNamespace is where CoreDNS/kube-dns lives on every cluster this platform
// targets (kind, and every managed Kubernetes offering used in the deployment plan).
const kubeSystemNamespace = "kube-system"

// BuildNetworkPolicy renders the ingress/egress rule lists for a sandboxed harness pod's
// SandboxTemplate.spec.networkPolicy (agent-sandbox's restricted NetworkPolicySpec subset —
// see this package's doc comment). Matches the implementation plan's D8 "standard" CNI
// profile shape: default-deny with DNS + control-plane pinholes, everything else blocked.
//
// kagentNamespace and systemNamespace are the two in-cluster namespaces a sandboxed harness
// legitimately needs to reach today: kagent-controller's A2A gateway (kagent-routed
// invocation isn't used by sandboxed harnesses directly, but tool-bound agents may still
// need it) and this operator's own namespace (mockllm in dev; the M7 provider router in
// prod). M6's egress gateway becomes the ONLY external-internet pinhole once it lands —
// until then, sandboxed harnesses simply have no path to the public internet at all, which
// is the correct fail-closed default, not a gap.
//
// Ingress allows same-namespace traffic (the direct task-invocation pattern earlier e2e
// tests exercise, a curl pod in the same namespace) plus the callers in systemNamespace that
// actually invoke a sandboxed harness: agentgateway deploys its per-Gateway proxy pod in the
// Gateway object's own namespace (this chart's release namespace, i.e. systemNamespace) and
// the session router runs in the ext-proc pod next to it, and every sandboxed agent is
// invoked through those two — found live in M15 verification, where the missing rule made
// every gateway-routed A2A call time out. systemIngress names those callers as pod label
// selectors inside systemNamespace (the gateway proxy's `gateway.networking.k8s.io/gateway-name`
// label, the ext-proc Deployment's `app` label); the rule admits exactly those pods. An empty
// systemIngress means no gateway is configured and admits the whole namespace, which is the
// only caller identity such a cluster has. kagentNamespace is deliberately NOT an ingress
// source: no invocation path routes through kagent-controller to reach a sandboxed harness pod.
//
// tools adds one egress pinhole per bound tool the harness calls inside the cluster: its
// Service's namespace, on its port. A tool in the agent's own (tenant) namespace was otherwise
// unreachable. A tool outside the cluster goes through the guardian's egress proxy instead.
func BuildNetworkPolicy(
	agentNamespace, kagentNamespace, systemNamespace string, systemIngress []map[string]string, tools []harness.ResolvedTool,
) map[string]any {
	toolRules := toolEgressRules(agentNamespace, tools)
	egress := make([]any, 0, 4+len(toolRules))
	egress = append(egress,
		dnsEgressRule(),
		namespaceEgressRule(kagentNamespace),
		namespaceEgressRule(systemNamespace),
		// The agent's own guardian proxies in the namespace (model proxy and egress
		// gateway, internal/controller/guardian.go).
		guardianEgressRule(),
	)
	egress = append(egress, toolRules...)
	return map[string]any{
		"ingress": []any{
			namespaceIngressRule(agentNamespace),
			systemIngressRule(systemNamespace, systemIngress),
		},
		"egress": egress,
	}
}

// toolEgressRules admits each in-cluster tool's namespace on the tool's port, once per
// namespace and port. A URL counts as in-cluster only when it names a Service unambiguously: a
// bare name (the agent's namespace), or a name under .svc (name.ns.svc[.cluster.local]).
func toolEgressRules(agentNamespace string, tools []harness.ResolvedTool) []any {
	seen := map[string]bool{}
	var rules []any
	for _, t := range tools {
		ns, port, ok := inClusterEndpoint(t.URL, agentNamespace)
		if !ok {
			continue
		}
		key := ns + ":" + strconv.FormatInt(port, 10)
		if seen[key] {
			continue
		}
		seen[key] = true
		rules = append(rules, map[string]any{
			"to":    []any{namespaceSelectorPeer(ns)},
			"ports": []any{map[string]any{"protocol": "TCP", "port": port}},
		})
	}
	return rules
}

// inClusterEndpoint parses a tool URL into the namespace and port of the Service it names.
func inClusterEndpoint(raw, agentNamespace string) (string, int64, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return "", 0, false
	}
	host := u.Hostname()
	var ns string
	switch labels := strings.Split(host, "."); {
	case len(labels) == 1:
		ns = agentNamespace
	case len(labels) >= 3 && labels[2] == "svc":
		ns = labels[1]
	default:
		return "", 0, false
	}
	port := int64(80)
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return "", 0, false
		}
		port = n
	}
	return ns, port, true
}

// guardianEgressRule admits egress to guardian proxy pods in the policy's own namespace on
// the model-proxy and egress-gateway ports.
func guardianEgressRule() map[string]any {
	return map[string]any{
		"to": []any{map[string]any{
			"podSelector": map[string]any{jsonKeyMatchLabels: map[string]any{platformv1beta1.LabelGuardian: "true"}},
		}},
		"ports": []any{
			map[string]any{"protocol": "TCP", "port": int64(intuticshim.SidecarPort)},
			map[string]any{"protocol": "TCP", "port": int64(intuticshim.EgressPort)},
		},
	}
}

func dnsEgressRule() map[string]any {
	return map[string]any{
		"to": []any{namespaceSelectorPeer(kubeSystemNamespace)},
		"ports": []any{
			map[string]any{"protocol": "UDP", "port": dnsPort},
			map[string]any{"protocol": "TCP", "port": dnsPort},
		},
	}
}

func namespaceEgressRule(namespace string) map[string]any {
	return map[string]any{"to": []any{namespaceSelectorPeer(namespace)}}
}

// namespaceIngressRule matches every pod in namespace via an empty podSelector plus an
// explicit namespaceSelector — a bare podSelector alone (no namespaceSelector) would match
// only the policy's own namespace implicitly, so being explicit here keeps the rule's
// intent obvious on review. The ingress mirror of namespaceEgressRule.
func namespaceIngressRule(namespace string) map[string]any {
	peer := namespaceSelectorPeer(namespace)
	peer["podSelector"] = map[string]any{}
	return map[string]any{"from": []any{peer}}
}

// systemIngressRule admits only the pods in namespace that match one of selectors (each a
// NetworkPolicyPeer with the namespaceSelector AND a podSelector, so the labels are matched in
// that namespace only). No selectors falls back to namespaceIngressRule — see
// BuildNetworkPolicy's doc.
func systemIngressRule(namespace string, selectors []map[string]string) map[string]any {
	if len(selectors) == 0 {
		return namespaceIngressRule(namespace)
	}
	from := make([]any, 0, len(selectors))
	for _, sel := range selectors {
		labels := make(map[string]any, len(sel))
		for k, v := range sel {
			labels[k] = v
		}
		peer := namespaceSelectorPeer(namespace)
		peer["podSelector"] = map[string]any{jsonKeyMatchLabels: labels}
		from = append(from, peer)
	}
	return map[string]any{"from": from}
}

// namespaceSelectorPeer builds a NetworkPolicyPeer matching every pod in namespace via its
// built-in kubernetes.io/metadata.name label.
func namespaceSelectorPeer(namespace string) map[string]any {
	return map[string]any{
		jsonKeyNamespaceSelector: map[string]any{
			jsonKeyMatchLabels: map[string]any{namespaceMetadataNameLabel: namespace},
		},
	}
}
