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

import "testing"

func TestDNSEgressAdmitsOpenShiftDNS(t *testing.T) {
	rule := DNSEgress()
	namespaces := map[string]bool{}
	for _, peer := range rule.To {
		namespaces[peer.NamespaceSelector.MatchLabels[namespaceMetadataNameLabel]] = true
	}
	ports := map[string]bool{}
	for _, p := range rule.Ports {
		ports[string(*p.Protocol)+"/"+p.Port.String()] = true
	}
	for _, ns := range []string{"kube-system", "openshift-dns"} {
		if !namespaces[ns] {
			t.Errorf("DNS in %s is not admitted: %v", ns, namespaces)
		}
	}
	for _, p := range []string{"UDP/53", "TCP/53", "UDP/5353", "TCP/5353"} {
		if !ports[p] {
			t.Errorf("port %s is not admitted: %v", p, ports)
		}
	}
}
