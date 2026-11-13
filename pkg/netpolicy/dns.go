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
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// openShiftDNSNamespace and openShiftDNSPort: OpenShift's DNS pods, which listen on 5353 behind
// the dns-default Service's port 53. A policy matches the pod's port, so 53 alone drops every
// lookup there (found on OKD 4.22, 2026-11-13).
const (
	openShiftDNSNamespace = "openshift-dns"
	openShiftDNSPort      = 5353
)

// DNSEgress admits the cluster's DNS: CoreDNS in kube-system, and OpenShift's in openshift-dns.
func DNSEgress() networkingv1.NetworkPolicyEgressRule {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns, openShiftDNS := intstr.FromInt32(dnsPort), intstr.FromInt32(openShiftDNSPort)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{namespacePeer(kubeSystemNamespace), namespacePeer(openShiftDNSNamespace)},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns},
			{Protocol: &udp, Port: &openShiftDNS}, {Protocol: &tcp, Port: &openShiftDNS},
		},
	}
}
