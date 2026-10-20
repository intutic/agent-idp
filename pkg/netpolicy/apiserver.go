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

package netpolicy

import (
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// APIServerEgress is how a pod the operator runs in a tenant namespace (a pool's endpoint picker)
// is let through the namespace's default-deny to the Kubernetes API server: the operator's copy of
// the chart's networkPolicy.apiServerEgress (charts/agent-idp templates/_helpers.tpl,
// agent-idp.apiServerEgress), so both render the same rule. A plain NetworkPolicy to the
// "kubernetes" Service's ClusterIP never matches under Cilium's kube-proxy replacement, which
// evaluates the traffic after DNAT; hence Cilium's kube-apiserver entity, or the control-plane
// endpoint CIDRs where no CiliumNetworkPolicy is served (GKE Dataplane V2).
type APIServerEgress struct {
	// Mode is "cilium" (the default) or "cidr".
	Mode string
	// CIDRs and Port are the control-plane endpoints, for Mode cidr.
	CIDRs []string
	Port  int32
}

// CiliumNetworkPolicyGVK is the Cilium kind the "cilium" mode renders.
var CiliumNetworkPolicyGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}

// APIServerEgressFromEnv reads the chart's API_SERVER_EGRESS_MODE, API_SERVER_EGRESS_CIDRS
// (comma-separated) and API_SERVER_EGRESS_PORT.
func APIServerEgressFromEnv(getenv func(string) string) (APIServerEgress, error) {
	e := APIServerEgress{Mode: getenv("API_SERVER_EGRESS_MODE"), Port: 443}
	if e.Mode == "" {
		e.Mode = "cilium"
	}
	for c := range strings.SplitSeq(getenv("API_SERVER_EGRESS_CIDRS"), ",") {
		if c = strings.TrimSpace(c); c != "" {
			e.CIDRs = append(e.CIDRs, c)
		}
	}
	if p := getenv("API_SERVER_EGRESS_PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return e, fmt.Errorf("API_SERVER_EGRESS_PORT %q is not a port", p)
		}
		e.Port = int32(n)
	}
	switch e.Mode {
	case "cilium":
	case "cidr":
		if len(e.CIDRs) == 0 {
			return e, fmt.Errorf("API_SERVER_EGRESS_MODE cidr needs API_SERVER_EGRESS_CIDRS")
		}
	default:
		return e, fmt.Errorf("API_SERVER_EGRESS_MODE %q is neither cilium nor cidr", e.Mode)
	}
	return e, nil
}

// Build renders the policy named name in namespace for pods matching podLabels.
func (e APIServerEgress) Build(namespace, name string, podLabels map[string]string) (client.Object, error) {
	if e.Mode == "cidr" {
		tcp, port := corev1.ProtocolTCP, intstr.FromInt32(e.Port)
		peers := make([]networkingv1.NetworkPolicyPeer, 0, len(e.CIDRs))
		for _, c := range e.CIDRs {
			peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: c}})
		}
		return &networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: podLabels},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{To: peers, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}}},
			},
		}, nil
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(CiliumNetworkPolicyGVK)
	u.SetNamespace(namespace)
	u.SetName(name)
	labels := make(map[string]any, len(podLabels))
	for k, v := range podLabels {
		labels[k] = v
	}
	err := unstructured.SetNestedMap(u.Object, map[string]any{
		"endpointSelector": map[string]any{"matchLabels": labels},
		"egress":           []any{map[string]any{"toEntities": []any{"kube-apiserver"}}},
	}, "spec")
	return u, err
}
