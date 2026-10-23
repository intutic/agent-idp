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

// Package netpolicy builds the typed NetworkPolicies this operator owns outright — as opposed to
// pkg/sandbox's rules, which agent-sandbox embeds into a SandboxTemplate and wraps in a policy of
// its own. First use: the per-namespace policy over an Agent Substrate WorkerPool's worker pods on
// the kagent 1.0 path. Workers are shared by every actor on the pool, so isolation is per pool and
// namespace, never per agent; that is stated where the policy is reported (NetworkReady).
package netpolicy

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	namespaceMetadataNameLabel = "kubernetes.io/metadata.name"
	kubeSystemNamespace        = "kube-system"
	dnsPort                    = 53
)

// WorkerPoolPolicyName is the name of the per-namespace policy over a WorkerPool's workers.
func WorkerPoolPolicyName(pool string) string { return "agentidp-workerpool-" + pool }

// BuildWorkerPoolNetworkPolicy selects a WorkerPool's worker pods in namespace (poolSelector is
// Substrate's own `ate.dev/worker-pool=<pool>` label) and admits only the flows a Substrate actor
// needs: ingress from Substrate's control plane and egress gateway in substrateNamespace (the
// atenet router dispatches turns to workers) and from the kagent controller's namespace; egress
// to DNS, to substrateNamespace (ate-api, snapshots, and the egress gateway that carries every
// model and tool call — actors never reach the model or a tool directly) and to kagentNamespace.
func BuildWorkerPoolNetworkPolicy(
	namespace, pool string, poolSelector map[string]string, kagentNamespace, substrateNamespace string,
) *networkingv1.NetworkPolicy {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(dnsPort)
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: WorkerPoolPolicyName(pool), Namespace: namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: poolSelector},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{From: []networkingv1.NetworkPolicyPeer{namespacePeer(substrateNamespace), namespacePeer(kagentNamespace)}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To:    []networkingv1.NetworkPolicyPeer{namespacePeer(kubeSystemNamespace)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{To: []networkingv1.NetworkPolicyPeer{namespacePeer(substrateNamespace), namespacePeer(kagentNamespace)}},
				// The one thing in its own namespace an actor may talk to: an agent's guardian
				// proxy (internal/controller/guardian.go), which holds the model credential.
				guardianEgressRule(),
			},
		},
	}
}

// GuardianPolicyName is the name of the policy over an agent's guardian proxy pods.
func GuardianPolicyName(agent string) string { return "agentidp-guardian-" + agent }

// guardianPort and guardianEgressPort are the guardian's model-proxy and egress-gateway ports
// (pkg/guardrails/intuticshim.SidecarPort / EgressPort).
const (
	guardianPort       = 4000
	guardianEgressPort = 4001
)

// BuildGuardianNetworkPolicy covers an agent's guardian proxy pods (GuardianPodLabels):
// ingress on the proxy port from any pod in the namespace (kagent 0.10.x agent pods) and from
// callerNamespaces — the Substrate namespace above all, because an actor's model call leaves
// the worker through Substrate's egress gateway (atenet-egress in ate-system), so that is the
// source a policy sees (found live: a same-namespace-only rule made every Substrate actor's call
// time out with a 503 from the egress gateway); egress to DNS and to systemNamespace only —
// LiteLLM and the approvals API live there, and a guardian never needs anything else.
//
// internet, set when the agent's policy asks for tool-call egress, adds egress to the public
// internet (everything but RFC 1918 and the link-local/metadata range) for the egress gateway
// container: the pod is the tenant's one door out, and the allowlist inside it decides per host.
func BuildGuardianNetworkPolicy(namespace, agent, systemNamespace string, internet bool, callerNamespaces ...string) *networkingv1.NetworkPolicy {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns, proxy, egress := intstr.FromInt32(dnsPort), intstr.FromInt32(guardianPort), intstr.FromInt32(guardianEgressPort)
	from := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	for _, ns := range callerNamespaces {
		if ns != "" && ns != namespace {
			from = append(from, namespacePeer(ns))
		}
	}
	egressRules := []networkingv1.NetworkPolicyEgressRule{
		{
			To:    []networkingv1.NetworkPolicyPeer{namespacePeer(kubeSystemNamespace)},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
		},
		{To: []networkingv1.NetworkPolicyPeer{namespacePeer(systemNamespace)}},
	}
	if internet {
		egressRules = append(egressRules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{
				CIDR:   "0.0.0.0/0",
				Except: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"},
			}}},
		})
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: GuardianPolicyName(agent), Namespace: namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: GuardianPodLabels(agent)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  from,
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &proxy}, {Protocol: &tcp, Port: &egress}},
			}},
			Egress: egressRules,
		},
	}
}

// GuardianPodLabels are the labels a guardian proxy pod carries for agent; the Deployment,
// its Service selector and BuildGuardianNetworkPolicy agree through this one function.
func GuardianPodLabels(agent string) map[string]string {
	return map[string]string{labelGuardian: "true", labelAgent: agent}
}

// Label keys mirrored from api/v1beta1 (this package stays free of the API module).
const (
	labelGuardian  = "platform.agentidp.io/guardian"
	labelAgent     = "platform.agentidp.io/agent"
	labelModelPool = "platform.agentidp.io/model-pool"
)

// liteLLMPodLabels and minioPodLabels are how the chart labels the model router's and the
// model store's pods (templates/litellm, templates/minio).
var (
	liteLLMPodLabels = map[string]string{"app": "litellm"}
	minioPodLabels   = map[string]string{"app": "minio"}
)

// modelStorePort is the model store's S3 port.
const modelStorePort = 9000

// ModelPoolPolicyName is the name of the policy over a ModelPool's serving pods.
func ModelPoolPolicyName(pool string) string { return "agentidp-modelpool-" + pool }

// ModelPoolPodLabels are the labels every engine's serving pods carry for pool; the builders,
// the router's egress policy (chart) and BuildModelPoolNetworkPolicy agree through this.
func ModelPoolPodLabels(pool string) map[string]string {
	return map[string]string{labelModelPool: pool}
}

// BuildModelPoolNetworkPolicy covers a ModelPool's serving pods (ModelPoolPodLabels) so a pool
// works in a namespace under the platform's default deny: ingress on servingPort from the model
// router in systemNamespace (the only caller an agent's traffic arrives through) and from the
// pool's own namespace (a tenant's probe), plus any traffic between the pool's own pods (a Ray
// head and its workers); egress to DNS, to the pool's own pods, to the model store in
// systemNamespace (the synced weights, pkg/backends/modelsync) and to the public internet on
// 80/443 for an engine-side pull (an Ollama library model) — never to the rest of the cluster.
// gatewayProxy, when set, is the shared Gateway's proxy pods' labels in systemNamespace: a pool in
// routing mode InferencePool is called by the proxy, on the replica its endpoint picker chose.
// scraper, when set, is the namespace Prometheus runs in: a pool that scales on its queue is
// scraped there, on servingPort's /metrics.
func BuildModelPoolNetworkPolicy(namespace, pool, systemNamespace string, servingPort int32, gatewayProxy map[string]string,
	scraper string) *networkingv1.NetworkPolicy {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns, serving := intstr.FromInt32(dnsPort), intstr.FromInt32(servingPort)
	https, http, store := intstr.FromInt32(443), intstr.FromInt32(80), intstr.FromInt32(modelStorePort)
	self := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: ModelPoolPodLabels(pool)}}
	router := networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceMetadataNameLabel: systemNamespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: liteLLMPodLabels},
	}
	callers := []networkingv1.NetworkPolicyPeer{router, {PodSelector: &metav1.LabelSelector{}}}
	if len(gatewayProxy) > 0 {
		callers = append(callers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceMetadataNameLabel: systemNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: gatewayProxy},
		})
	}
	if scraper != "" {
		callers = append(callers, namespacePeer(scraper))
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: ModelPoolPolicyName(pool), Namespace: namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: ModelPoolPodLabels(pool)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From:  callers,
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &serving}},
				},
				{From: []networkingv1.NetworkPolicyPeer{self}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To:    []networkingv1.NetworkPolicyPeer{namespacePeer(kubeSystemNamespace)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{To: []networkingv1.NetworkPolicyPeer{self}},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceMetadataNameLabel: systemNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: minioPodLabels},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &store}},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{
						CIDR:   "0.0.0.0/0",
						Except: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"},
					}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &https}, {Protocol: &tcp, Port: &http}},
				},
			},
		},
	}
}

// guardianEgressRule admits egress to any guardian proxy pod in the policy's own namespace,
// on the model-proxy and egress-gateway ports.
func guardianEgressRule() networkingv1.NetworkPolicyEgressRule {
	tcp := corev1.ProtocolTCP
	proxy, egress := intstr.FromInt32(guardianPort), intstr.FromInt32(guardianEgressPort)
	return networkingv1.NetworkPolicyEgressRule{
		To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelGuardian: "true"}}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &proxy}, {Protocol: &tcp, Port: &egress}},
	}
}

func namespacePeer(namespace string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceMetadataNameLabel: namespace}},
	}
}

// AgentPolicyName is the name of the policy over a kagent 0.10.x agent's own pods.
func AgentPolicyName(agent string) string { return "agentidp-agent-" + agent }

// BuildAgentNetworkPolicy covers the pods kagent 0.10.x runs for agent (labelled
// platform.agentidp.io/agent=<agent>, see pkg/kagent's agentPodLabels): the same pinholes a
// sandboxed harness gets from pkg/sandbox.BuildNetworkPolicy. Ingress from the agent's own
// namespace, from the gateway callers in systemNamespace (systemIngress: pod label selectors,
// the whole namespace when none are configured) and from kagentNamespace (kagent-controller
// dispatches to and health-checks its agents); egress to DNS, kagentNamespace, systemNamespace
// (LiteLLM, tools, the approvals API) and the namespace's guardian proxies.
func BuildAgentNetworkPolicy(namespace, agent, kagentNamespace, systemNamespace string, systemIngress []map[string]string) *networkingv1.NetworkPolicy {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(dnsPort)
	from := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	if len(systemIngress) == 0 {
		from = append(from, namespacePeer(systemNamespace))
	}
	for _, sel := range systemIngress {
		peer := namespacePeer(systemNamespace)
		peer.PodSelector = &metav1.LabelSelector{MatchLabels: sel}
		from = append(from, peer)
	}
	from = append(from, namespacePeer(kagentNamespace))
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "NetworkPolicy", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: AgentPolicyName(agent), Namespace: namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelAgent: agent}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To:    []networkingv1.NetworkPolicyPeer{namespacePeer(kubeSystemNamespace)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{To: []networkingv1.NetworkPolicyPeer{namespacePeer(kagentNamespace), namespacePeer(systemNamespace)}},
				guardianEgressRule(),
			},
		},
	}
}
