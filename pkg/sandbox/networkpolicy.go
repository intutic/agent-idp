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
// tests exercise, a curl pod in the same namespace) plus traffic from systemNamespace —
// found live in M15 verification: agentgateway deploys its per-Gateway proxy pod in the
// Gateway object's own namespace (this chart's release namespace, i.e. systemNamespace),
// and every sandboxed agent is now invoked through that shared proxy rather than
// in-namespace, so ingress must allow it explicitly or every gateway-routed A2A call to a
// sandboxed harness times out. kagentNamespace is deliberately NOT an ingress source: no
// invocation path routes through kagent-controller to reach a sandboxed harness pod.
// Production tightening (restrict to the gateway proxy's specific ServiceAccount/label) is
// a follow-up once that identity is stable.
func BuildNetworkPolicy(agentNamespace, kagentNamespace, systemNamespace string) map[string]any {
	return map[string]any{
		"ingress": []any{
			namespaceIngressRule(agentNamespace),
			namespaceIngressRule(systemNamespace),
		},
		"egress": []any{
			dnsEgressRule(),
			namespaceEgressRule(kagentNamespace),
			namespaceEgressRule(systemNamespace),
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

// namespaceSelectorPeer builds a NetworkPolicyPeer matching every pod in namespace via its
// built-in kubernetes.io/metadata.name label.
func namespaceSelectorPeer(namespace string) map[string]any {
	return map[string]any{
		jsonKeyNamespaceSelector: map[string]any{
			jsonKeyMatchLabels: map[string]any{namespaceMetadataNameLabel: namespace},
		},
	}
}
