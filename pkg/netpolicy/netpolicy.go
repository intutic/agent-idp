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
			},
		},
	}
}

func namespacePeer(namespace string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceMetadataNameLabel: namespace}},
	}
}
