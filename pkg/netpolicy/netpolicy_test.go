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
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
)

func TestBuildWorkerPoolNetworkPolicy(t *testing.T) {
	np := BuildWorkerPoolNetworkPolicy("team-a", "kagent-default", map[string]string{"ate.dev/worker-pool": "kagent-default"}, "kagent", "ate-system")
	if np.Name != "agentidp-workerpool-kagent-default" || np.Namespace != "team-a" || np.Kind != "NetworkPolicy" {
		t.Errorf("identity = %s/%s %s", np.Namespace, np.Name, np.Kind)
	}
	if np.Spec.PodSelector.MatchLabels["ate.dev/worker-pool"] != "kagent-default" {
		t.Errorf("podSelector = %v, want Substrate's own worker label", np.Spec.PodSelector.MatchLabels)
	}
	if len(np.Spec.PolicyTypes) != 2 {
		t.Errorf("policyTypes = %v, want ingress and egress", np.Spec.PolicyTypes)
	}
	namespaces := func(peers []networkingv1.NetworkPolicyPeer) []string {
		out := make([]string, 0, len(peers))
		for _, p := range peers {
			out = append(out, p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
		}
		return out
	}
	if got := namespaces(np.Spec.Ingress[0].From); len(got) != 2 || got[0] != "ate-system" || got[1] != "kagent" {
		t.Errorf("ingress from = %v", got)
	}
	if len(np.Spec.Egress) != 3 || namespaces(np.Spec.Egress[0].To)[0] != "kube-system" || len(np.Spec.Egress[0].Ports) != 2 {
		t.Errorf("egress[0] must be DNS to kube-system: %+v", np.Spec.Egress[0])
	}
	if got := namespaces(np.Spec.Egress[1].To); len(got) != 2 || got[0] != "ate-system" || got[1] != "kagent" {
		t.Errorf("egress to = %v — model and tool traffic leaves through Substrate's egress gateway, nothing else", got)
	}
}

func TestBuildGuardianNetworkPolicy(t *testing.T) {
	np := BuildGuardianNetworkPolicy("team-a", "planner", "agentidp-system", false, "ate-system", "kagent", "team-a", "")
	if np.Name != "agentidp-guardian-planner" || np.Spec.PodSelector.MatchLabels["platform.agentidp.io/agent"] != "planner" {
		t.Errorf("identity/selector wrong: %s %v", np.Name, np.Spec.PodSelector.MatchLabels)
	}
	if len(np.Spec.Ingress) != 1 || np.Spec.Ingress[0].From[0].PodSelector == nil || np.Spec.Ingress[0].Ports[0].Port.IntValue() != 4000 {
		t.Errorf("ingress must be on the proxy port, from the namespace's pods first: %+v", np.Spec.Ingress)
	}
	from := np.Spec.Ingress[0].From
	nsOf := func(p networkingv1.NetworkPolicyPeer) string {
		return p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
	}
	if len(from) != 3 || nsOf(from[1]) != "ate-system" || nsOf(from[2]) != "kagent" {
		t.Errorf("callers must be the Substrate egress gateway's and kagent's namespaces, the own namespace and blanks dropped: %+v", from)
	}
	if len(np.Spec.Egress) != 2 || np.Spec.Egress[1].To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "agentidp-system" {
		t.Errorf("egress must be DNS plus the system namespace: %+v", np.Spec.Egress)
	}
	if len(np.Spec.Ingress[0].Ports) != 2 {
		t.Errorf("ingress must cover the model proxy and the egress gateway ports: %+v", np.Spec.Ingress[0].Ports)
	}
	withInternet := BuildGuardianNetworkPolicy("team-a", "planner", "agentidp-system", true)
	last := withInternet.Spec.Egress[len(withInternet.Spec.Egress)-1]
	if len(withInternet.Spec.Egress) != 3 || last.To[0].IPBlock == nil || last.To[0].IPBlock.CIDR != "0.0.0.0/0" || len(last.To[0].IPBlock.Except) != 4 {
		t.Errorf("with egress requested the gateway may reach the internet minus private and link-local ranges: %+v", last)
	}
}

func TestBuildAgentNetworkPolicy(t *testing.T) {
	np := BuildAgentNetworkPolicy("team-a", "planner", "kagent", "agentidp-system",
		[]map[string]string{{"gateway.networking.k8s.io/gateway-name": "agentidp-gateway"}, {"app": "agentidp-gateway-extproc"}})
	if np.Name != "agentidp-agent-planner" || np.Spec.PodSelector.MatchLabels["platform.agentidp.io/agent"] != "planner" {
		t.Errorf("identity/selector wrong: %s %v", np.Name, np.Spec.PodSelector.MatchLabels)
	}
	from := np.Spec.Ingress[0].From
	if len(from) != 4 || from[0].PodSelector == nil || from[1].PodSelector.MatchLabels["gateway.networking.k8s.io/gateway-name"] != "agentidp-gateway" ||
		from[3].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kagent" {
		t.Errorf("ingress must be own namespace, the two gateway callers, kagent: %+v", from)
	}
	if len(np.Spec.Egress) != 3 || np.Spec.Egress[2].To[0].PodSelector.MatchLabels["platform.agentidp.io/guardian"] != "true" {
		t.Errorf("egress must be DNS, kagent + system namespaces, guardian proxies: %+v", np.Spec.Egress)
	}
	fallback := BuildAgentNetworkPolicy("team-a", "planner", "kagent", "agentidp-system", nil)
	if f := fallback.Spec.Ingress[0].From; len(f) != 3 || f[1].PodSelector != nil {
		t.Errorf("without gateway callers the whole system namespace is admitted: %+v", f)
	}
}

func TestBuildModelPoolNetworkPolicy(t *testing.T) {
	np := BuildModelPoolNetworkPolicy("team-a", "qwen", "agentidp-system", 11434, nil, "")
	if np.Name != "agentidp-modelpool-qwen" || np.Namespace != "team-a" {
		t.Fatalf("identity = %s/%s", np.Namespace, np.Name)
	}
	if got := np.Spec.PodSelector.MatchLabels["platform.agentidp.io/model-pool"]; got != "qwen" {
		t.Fatalf("selects %v, want the pool label", np.Spec.PodSelector.MatchLabels)
	}
	if len(np.Spec.Ingress) != 2 || len(np.Spec.Ingress[0].From) != 2 || np.Spec.Ingress[0].Ports[0].Port.IntValue() != 11434 {
		t.Fatalf("ingress = %+v", np.Spec.Ingress)
	}
	router := np.Spec.Ingress[0].From[0]
	if router.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "agentidp-system" || router.PodSelector.MatchLabels["app"] != "litellm" {
		t.Fatalf("first ingress peer must be the router: %+v", router)
	}
	if len(np.Spec.Egress) != 4 || np.Spec.Egress[3].To[0].IPBlock == nil || len(np.Spec.Egress[3].Ports) != 2 {
		t.Fatalf("egress must be DNS, the pool itself, the model store and the internet on 80/443: %+v", np.Spec.Egress)
	}
	if store := np.Spec.Egress[2]; store.To[0].PodSelector.MatchLabels["app"] != "minio" || store.Ports[0].Port.IntValue() != 9000 {
		t.Fatalf("third egress rule must be the model store on 9000: %+v", store)
	}
}

func TestBuildModelPoolNetworkPolicy_Scraper(t *testing.T) {
	scraped := BuildModelPoolNetworkPolicy("team-a", "qwen", "agentidp-system", 8000, nil, "monitoring")
	from := scraped.Spec.Ingress[0].From
	last := from[len(from)-1]
	if last.NamespaceSelector == nil || last.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "monitoring" || last.PodSelector != nil {
		t.Errorf("serving-port callers end with %+v, want the whole monitoring namespace", last)
	}
	if plain := BuildModelPoolNetworkPolicy("team-a", "qwen", "agentidp-system", 8000, nil, ""); len(plain.Spec.Ingress[0].From) != len(from)-1 {
		t.Error("without a scraper, no namespace beyond the router and the pool's own is admitted")
	}
}
