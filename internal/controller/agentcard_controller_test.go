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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// fakeAgentCardUsage answers per-agent sums from fixed values, recording the alias queried.
type fakeAgentCardUsage struct {
	total, trailing float64
	anomalies       int
	err             error
	agents          []string
	since           time.Time
}

func (f *fakeAgentCardUsage) SumByAgent(_ context.Context, agent string) (metering.AgentUsage, error) {
	f.agents = append(f.agents, agent)
	return metering.AgentUsage{USDCost: f.total}, f.err
}

func (f *fakeAgentCardUsage) CountAnomaliesSince(_ context.Context, _ string, _ time.Time) (int, error) {
	return f.anomalies, f.err
}

func (f *fakeAgentCardUsage) SumByAgentSince(_ context.Context, agent string, since time.Time) (metering.AgentUsage, error) {
	f.since = since
	return metering.AgentUsage{USDCost: f.trailing}, f.err
}

var _ = Describe("AgentCard", func() {
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)

	newNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "agentcard-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}

	newAgent := func(ns, name string) *platformv1beta1.ManagedAgent {
		ceiling := resource.MustParse("1")
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Purpose: "Plans release work",
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model: platformv1beta1.ModelSpec{
					Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "anthropic", Model: "claude-sonnet",
				},
				Tools: []platformv1beta1.ToolSpec{
					{Name: "memory", Kind: "RemoteMCPServer", ToolBindingRef: "memory-binding", ToolNames: []string{"memory_read"}},
					{Name: "search", Kind: "Service", URL: "http://search"},
				},
				Guardrails: platformv1beta1.GuardrailSpec{PolicyRef: "strict", CostCeilingUSD: &ceiling},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		return ma
	}

	reconcileCard := func(r *AgentCardReconciler, ns, name string) *platformv1beta1.AgentCard {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())
		card := &platformv1beta1.AgentCard{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, card)).To(Succeed())
		return card
	}

	It("is created by the ManagedAgent reconciler, owned by the agent, and named after it", func() {
		ns := newNamespace()
		ma := newAgent(ns, "planner")
		var calls []string
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			SubReconcilers: recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))}
		key := types.NamespacedName{Namespace: ns, Name: ma.Name}
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}

		card := &platformv1beta1.AgentCard{}
		Expect(k8sClient.Get(ctx, key, card)).To(Succeed())
		Expect(card.Spec.AgentRef).To(Equal(ma.Name))
		Expect(card.OwnerReferences).To(HaveLen(1))
		Expect(card.OwnerReferences[0].UID).To(Equal(ma.UID))
		Expect(*card.OwnerReferences[0].Controller).To(BeTrue())

		// The card controller follows the agent's own changes (its endpoint is the discovery
		// document's url), not only its polling period.
		cardReconciler := &AgentCardReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		Expect(cardReconciler.cardsForAgent(ctx, ma)).To(ConsistOf(reconcile.Request{NamespacedName: key}))
		Expect(cardReconciler.cardsForAgent(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "nobody"}})).To(BeEmpty())

		// A card for a different agent name is rejected by the API.
		other := &platformv1beta1.AgentCard{
			ObjectMeta: metav1.ObjectMeta{Name: "second-card", Namespace: ns},
			Spec:       platformv1beta1.AgentCardSpec{AgentRef: ma.Name},
		}
		err := k8sClient.Create(ctx, other)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be named after the ManagedAgent"))
	})

	It("projects tools, memory, policies, workflow edges, cost, and risk, and follows mutations", func() {
		ns := newNamespace()
		ma := newAgent(ns, "planner")
		ma.Status.Endpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/" + ns + "/planner/"
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		Expect(k8sClient.Create(ctx, &platformv1beta1.AgentCard{
			ObjectMeta: metav1.ObjectMeta{Name: ma.Name, Namespace: ns},
			Spec:       platformv1beta1.AgentCardSpec{AgentRef: ma.Name},
		})).To(Succeed())

		Expect(k8sClient.Create(ctx, &platformv1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "release-ws", Namespace: ns},
			Spec:       platformv1beta1.WorkspaceSpec{TenantRef: "acme"},
		})).To(Succeed())
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "strict", Namespace: ns},
			Spec: platformv1beta1.GuardrailPolicySpec{
				Provider: "intutic",
				DLP:      platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)},
				Egress:   platformv1beta1.GuardrailEgressSpec{Allow: []string{"api.github.com"}, DefaultPolicy: "deny"},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		tb := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "memory-binding", Namespace: ns},
			Spec: platformv1beta1.ToolBindingSpec{AgentRef: ma.Name, CredentialSource: "spiffe",
				ToolRef: platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: "memory"},
				Spiffe:  &platformv1beta1.ToolBindingSpiffe{URL: "https://memory:8443/mcp", ServerID: "spiffe://agentidp.dev/ns/x/sa/y"}},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionTrue, "Bound", "")
		Expect(k8sClient.Status().Update(ctx, tb)).To(Succeed())
		// A UTCP provider bound to the agent: its capability names the manual's tools (row 7).
		utcpBinding := &platformv1beta1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "utcp-binding", Namespace: ns},
			Spec: platformv1beta1.ToolBindingSpec{AgentRef: ma.Name, CredentialSource: "secret", SecretRef: "utcp-cred",
				ToolRef: platformv1beta1.ToolBindingToolRef{Kind: platformv1beta1.ToolKindUTCP, Name: "echo-provider"},
				UTCP:    &platformv1beta1.ToolBindingUTCP{ManualURL: "http://mock-utcp:8080/utcp"}},
		}
		Expect(k8sClient.Create(ctx, utcpBinding)).To(Succeed())
		utcpBinding.Status.Tools = []string{"echo"}
		setCondition(&utcpBinding.Status.Conditions, utcpBinding.Generation, conditionToolBindingBound, metav1.ConditionTrue, "ManualFetched", "")
		Expect(k8sClient.Status().Update(ctx, utcpBinding)).To(Succeed())
		Expect(k8sClient.Create(ctx, &platformv1beta1.MemoryBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "notes", Namespace: ns},
			Spec:       platformv1beta1.MemoryBindingSpec{AgentRef: ma.Name, MemoryClassRef: "pgvector-dev", Scope: "session"},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &platformv1beta1.AgentWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "release", Namespace: ns},
			Spec: platformv1beta1.AgentWorkflowSpec{Steps: []platformv1beta1.AgentWorkflowStep{
				{Name: "research", AgentRef: "researcher", Input: "go"},
				{Name: "plan", AgentRef: ma.Name, Dependencies: []string{"research"}, Input: "{{steps.research.output}}"},
			}},
		})).To(Succeed())

		usage := &fakeAgentCardUsage{total: 0.570001, trailing: 0.6}
		r := &AgentCardReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: usage, Now: func() time.Time { return now }}
		card := reconcileCard(r, ns, ma.Name)
		st := card.Status

		Expect(conditionTrue(st.Conditions, conditionAgentCardProjected)).To(BeTrue())
		Expect(findCondition(st.Conditions, conditionAgentCardProjected).Reason).To(Equal(reasonAgentCardRefreshed))
		Expect(st.Purpose).To(Equal("Plans release work"))
		Expect(st.A2AProtocolVersions).To(Equal([]string{"1.0", "0.3"}), "on the default kagent 1.0, the session router bridges both versions")
		Expect(st.Owner).To(Equal(platformv1beta1.AgentCardOwner{Tenant: "acme", Workspace: "release-ws"}))
		Expect(st.AgentGeneration).To(Equal(ma.Generation))
		Expect(st.Capabilities).To(ConsistOf(
			platformv1beta1.AgentCardCapability{Name: "memory", Kind: "RemoteMCPServer", ToolNames: []string{"memory_read"},
				ToolBindingRef: "memory-binding", CredentialSource: "spiffe", Bound: true},
			platformv1beta1.AgentCardCapability{Name: "search", Kind: "Service", Bound: true},
			platformv1beta1.AgentCardCapability{Name: "echo-provider", Kind: platformv1beta1.ToolKindUTCP, ToolNames: []string{"echo"},
				ToolBindingRef: "utcp-binding", CredentialSource: "secret", Bound: true},
		))
		Expect(st.MemoryBindings).To(Equal([]platformv1beta1.AgentCardMemory{{Name: "notes", Scope: "session", MemoryClass: "pgvector-dev"}}))
		Expect(st.Dependencies).To(Equal([]platformv1beta1.AgentCardDependency{{AgentRef: "researcher", Workflow: "release", Step: "plan"}}))
		Expect(st.Policies.Guardrail).To(Equal("strict"))
		Expect(st.PermissionsSummary).To(Equal(platformv1beta1.AgentCardPermissions{
			EgressDefault: "deny", EgressAllow: []string{"api.github.com"}, DLP: "secrets", ModelProviders: []string{"anthropic"},
		}))

		By("metering: cost is the exact micro-dollar sum for the agent's LiteLLM key alias")
		Expect(usage.agents).To(ContainElement(litellm.KeyAlias(ns, ma.Name)))
		Expect(usage.since).To(Equal(now.Add(-24 * time.Hour)))
		Expect(st.CostToDateUSD.AsDec().String()).To(Equal("0.570001"))

		By("risk: not sandboxed (+20), prompt injection off (+10), 24h spend $0.60 of a $1 ceiling (+15)")
		Expect(st.RiskScore).To(Equal(int32(45)))
		Expect(st.RiskFactors).To(HaveLen(3))

		By("mutating the agent and policy and removing the tool binding: the next refresh follows")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "strict"}, gp)).To(Succeed())
		gp.Spec.PromptInjection.Enabled = true
		Expect(k8sClient.Update(ctx, gp)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ma.Name}, ma)).To(Succeed())
		ma.Spec.Guardrails.DLP = "none"
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		Expect(k8sClient.Delete(ctx, tb)).To(Succeed())

		st = reconcileCard(r, ns, ma.Name).Status
		Expect(st.AgentGeneration).To(Equal(ma.Generation), "the served card version follows the agent's spec")
		Expect(st.PermissionsSummary.DLP).To(Equal("none"))
		Expect(st.PermissionsSummary.PromptInjection).To(BeTrue())
		Expect(st.Capabilities[0].Bound).To(BeFalse(), "a tool whose binding is gone is not usable")
		// +20 no sandbox, +15 DLP off, +15 velocity; prompt injection now on.
		Expect(st.RiskScore).To(Equal(int32(50)))

		By("behavioral anomalies in the last 24h (M24) raise the risk score")
		usage.anomalies = 2
		st = reconcileCard(r, ns, ma.Name).Status
		Expect(st.RiskScore).To(Equal(int32(70)))
		Expect(st.RiskFactors).To(ContainElement("2 behavioral anomalies in the last 24h (+20)"))

		By("the served A2A document reflects the card and omits the unbound tool")
		doc, ok, err := (&GatewayExtProcCardSource{Client: k8sClient}).Card(ctx, ns, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		var a2a map[string]any
		Expect(json.Unmarshal(doc, &a2a)).To(Succeed())
		Expect(a2a["description"]).To(Equal("Plans release work"))
		Expect(a2a["url"]).To(Equal(ma.Status.Endpoint))
		skills := a2a["skills"].([]any)
		Expect(skills).To(HaveLen(2), "search and the UTCP provider; the unbound memory tool is omitted")
		Expect(skills[1].(map[string]any)["description"]).To(Equal(`UTCP tool "echo-provider" exposing echo`), "the manual's tools name the skill")
	})

	It("reports PartialData and omits cost when metering is unavailable", func() {
		ns := newNamespace()
		ma := newAgent(ns, "planner")
		Expect(k8sClient.Create(ctx, &platformv1beta1.AgentCard{
			ObjectMeta: metav1.ObjectMeta{Name: ma.Name, Namespace: ns},
			Spec:       platformv1beta1.AgentCardSpec{AgentRef: ma.Name},
		})).To(Succeed())

		for _, store := range []AgentCardUsageStore{nil, &fakeAgentCardUsage{err: errors.New("connection refused")}} {
			r := &AgentCardReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: store, Now: func() time.Time { return now }}
			st := reconcileCard(r, ns, ma.Name).Status
			cond := findCondition(st.Conditions, conditionAgentCardProjected)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(reasonAgentCardPartialData))
			Expect(st.CostToDateUSD).To(BeNil())
			Expect(st.Purpose).To(Equal("Plans release work"), "everything else still projects")
		}
	})

	It("reports AgentNotFound for a card whose agent does not exist, and the gateway does not serve it", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1beta1.AgentCard{
			ObjectMeta: metav1.ObjectMeta{Name: "ghost", Namespace: ns},
			Spec:       platformv1beta1.AgentCardSpec{AgentRef: "ghost"},
		})).To(Succeed())
		r := &AgentCardReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now }}
		st := reconcileCard(r, ns, "ghost").Status
		cond := findCondition(st.Conditions, conditionAgentCardProjected)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonAgentCardNotFound))

		_, ok, err := (&GatewayExtProcCardSource{Client: k8sClient}).Card(ctx, ns, "ghost")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("AgentCard A2A versions", func() {
	It("offers A2A 1.0 wherever the platform carries it, and 0.3 only on kagent 0.10's own server", func() {
		sandboxed := &platformv1beta1.ManagedAgent{Spec: platformv1beta1.ManagedAgentSpec{Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}}}
		declarative := &platformv1beta1.ManagedAgent{Spec: platformv1beta1.ManagedAgentSpec{Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(false)}}}
		v010 := &AgentCardReconciler{Kagent: KagentOptions{API: kagent.V1alpha2}}
		v1 := &AgentCardReconciler{Kagent: KagentOptions{API: kagent.V1alpha3}}
		Expect(v010.a2aProtocolVersions(sandboxed)).To(Equal([]string{"1.0", "0.3"}))
		Expect(v010.a2aProtocolVersions(declarative)).To(Equal([]string{"0.3"}))
		Expect(v1.a2aProtocolVersions(declarative)).To(Equal([]string{"1.0", "0.3"}), "the session router bridges both to the instance")
	})
})
