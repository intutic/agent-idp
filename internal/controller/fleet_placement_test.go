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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/fleet"
)

var _ = Describe("ManagedAgent fleet placement", func() {
	createNamespace := func(prefix string) string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}

	// fleetMember records a Ready member cluster whose ManagedCluster (and so its ManifestWork
	// namespace) is clusterNS. labels scope it to one spec, since FleetClusters are cluster-scoped.
	fleetMember := func(clusterNS, jurisdiction, tenant string, labels map[string]string) *platformv1beta1.FleetCluster {
		fc := &platformv1beta1.FleetCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterNS},
			Spec: platformv1beta1.FleetClusterSpec{
				Backend:      platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: clusterNS}},
				Jurisdiction: jurisdiction, Tenant: tenant, Labels: labels,
			},
		}
		Expect(k8sClient.Create(ctx, fc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, fc) })
		setFleetMemberReady(fc, true)
		return fc
	}

	// feedBack simulates the spoke work agent applying the agent and reporting its status.
	feedBack := func(cluster, workName, agentNS, agentName, phase, ready string) {
		w := &unstructured.Unstructured{}
		w.SetGroupVersionKind(fleet.ManifestWorkGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: cluster, Name: workName}, w)).To(Succeed())
		str := func(name, v string) any {
			return map[string]any{"name": name, "fieldValue": map[string]any{"type": "String", "string": v}}
		}
		Expect(unstructured.SetNestedField(w.Object, map[string]any{
			"manifests": []any{map[string]any{
				"resourceMeta": map[string]any{"ordinal": int64(2), "group": "platform.agentidp.io", "version": "v1beta1",
					"kind": "ManagedAgent", "resource": "managedagents", "namespace": agentNS, "name": agentName},
				"conditions": []any{map[string]any{"type": "Applied", "status": "True", "reason": "AppliedManifestComplete",
					"message": "", "lastTransitionTime": "2026-09-17T00:00:00Z"}},
				"statusFeedback": map[string]any{"values": []any{str(fleet.FeedbackPhase, phase), str(fleet.FeedbackReady, ready)}},
			}},
		}, "status", "resourceStatus")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, w)).To(Succeed())
	}

	It("places an EU tenant's agent on an eligible EU member, propagates its graph, feeds status back, re-places, and tears down", func() {
		agentNS := createNamespace("fleet-agents")
		spokeEU, spokeEU2, spokeUS := createNamespace("spoke-eu"), createNamespace("spoke-eu2"), createNamespace("spoke-us")
		scope := map[string]string{"envtest.agentidp.io/spec": randSuffix()}
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "fleet-tenant-" + randSuffix()},
			Spec: platformv1beta1.TenantSpec{Residency: "eu"}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		Expect(k8sClient.Create(ctx, &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "fleet-guardrails", Namespace: agentNS},
			Spec:       platformv1beta1.GuardrailPolicySpec{Provider: "intutic"},
		})).To(Succeed())
		// The namespace's onboarding travels with the agent (Part 1 S7): on a kagent 1.0 spoke the
		// Workspace is what gives the namespace its Substrate WorkerPool.
		Expect(k8sClient.Create(ctx, &platformv1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: agentNS},
			Spec:       platformv1beta1.WorkspaceSpec{TenantRef: tenant.Name},
		})).To(Succeed())

		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "placed", Namespace: agentNS},
			Spec: platformv1beta1.ManagedAgentSpec{
				TenantRef:  tenant.Name,
				Harness:    platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:      platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "mistral", Model: "m"},
				Guardrails: platformv1beta1.GuardrailSpec{PolicyRef: "fleet-guardrails"},
				Placement:  &platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{MatchLabels: scope}},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())

		var calls []string
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			SubReconcilers: recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))}
		key := types.NamespacedName{Namespace: agentNS, Name: ma.Name}
		reconcileAgent := func() *platformv1beta1.ManagedAgent {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got
		}
		reconcileAgent() // finalizer

		By("only a US member: nothing is eligible, the residency jurisdiction is reported, nothing runs locally")
		fleetMember(spokeUS, "US", "", scope)
		got := reconcileAgent()
		Expect(calls).To(BeEmpty(), "a placed agent must never run on the hub")
		placed := findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced)
		Expect(placed.Reason).To(Equal("NoMatchingClusters"))
		Expect(placed.Message).To(ContainSubstring("1 outside the required jurisdiction"))
		Expect(got.Status.Placement.Jurisdiction).To(Equal("EU"))

		By("an EU member joins: a ManifestWork carries the agent graph there, without spec.placement")
		fleetMember(spokeEU, "EU", "", scope)
		got = reconcileAgent()
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced).Reason).To(Equal("Applying"))
		workName := fleet.WorkName(agentNS, ma.Name)
		work := &unstructured.Unstructured{}
		work.SetGroupVersionKind(fleet.ManifestWorkGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeEU, Name: workName}, work)).To(Succeed())
		Expect(work.GetLabels()).To(HaveKeyWithValue(platformv1beta1.LabelOwnerUID, string(got.UID)))
		items, _, _ := unstructured.NestedSlice(work.Object, "spec", "workload", "manifests")
		kinds := map[string]map[string]any{}
		for _, item := range items {
			m := item.(map[string]any)
			kinds[m["kind"].(string)] = m
		}
		Expect(kinds).To(HaveKey("Namespace"))
		Expect(kinds).To(HaveKey("Tenant"))
		Expect(kinds).To(HaveKey("Workspace"))
		Expect(kinds["Workspace"]["spec"]).To(HaveKeyWithValue("tenantRef", tenant.Name))
		Expect(kinds["Workspace"]).NotTo(HaveKey("status"))
		Expect(kinds).To(HaveKey("GuardrailPolicy"))
		Expect(kinds).To(HaveKey("ManagedAgent"))
		Expect(kinds["ManagedAgent"]["spec"]).NotTo(HaveKey("placement"))
		Expect(kinds["ManagedAgent"]).NotTo(HaveKey("status"))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeUS, Name: workName}, work)).NotTo(Succeed())

		By("the spoke feeds back Ready and reports its full status: the hub agent is Ready and shows the spoke's conditions")
		feedBack(spokeEU, workName, agentNS, ma.Name, "Ready", "True")
		reported := metav1.NewTime(time.Unix(1_800_000_000, 0))
		Expect(k8sClient.Create(ctx, &platformv1beta1.PlacedAgentReport{
			ObjectMeta: metav1.ObjectMeta{Namespace: spokeEU, Name: workName},
			Spec: platformv1beta1.PlacedAgentReportSpec{AgentNamespace: agentNS, AgentName: ma.Name, ObservedGeneration: 1,
				OperatorVersion: "spoke-1", ReportTime: reported, Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "AllFacetsReady", LastTransitionTime: reported},
				}},
		})).To(Succeed())
		got = reconcileAgent()
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
		Expect(got.Status.Placement.Clusters).To(HaveLen(1))
		placedOn := got.Status.Placement.Clusters[0]
		Expect(placedOn).To(MatchFields(IgnoreExtras, Fields{
			"Cluster": Equal(spokeEU), "Backend": Equal("ocm"), "Operator": Equal(platformv1beta1.FleetClusterOperatorPlatform),
			"Applied": BeTrue(), "Phase": Equal("Ready"), "Ready": Equal("True"),
			"ObservedGeneration": Equal(int64(1)), "OperatorVersion": Equal("spoke-1"),
		}))
		Expect(placedOn.Conditions).To(ConsistOf(HaveField("Reason", "AllFacetsReady")))
		Expect(placedOn.LastReportTime.Equal(&reported)).To(BeTrue())
		Expect(conditionTrue(got.Status.Conditions, platformv1beta1.ConditionReady)).To(BeTrue())

		By("a second EU member, cordoned: the agent stays where it is")
		eu2 := fleetMember(spokeEU2, "EU", "", scope)
		eu2.Spec.Cordoned = true
		Expect(k8sClient.Update(ctx, eu2)).To(Succeed())
		got = reconcileAgent()
		Expect(got.Status.Placement.Clusters).To(HaveLen(1))
		Expect(got.Status.Placement.Clusters[0].Cluster).To(Equal(spokeEU))

		By("the tenant moves to US: the EU work is withdrawn and a US one created")
		tenant.Spec.Residency = "us"
		Expect(k8sClient.Update(ctx, tenant)).To(Succeed())
		got = reconcileAgent()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeUS, Name: workName}, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "work.open-cluster-management.io/v1", "kind": "ManifestWork"}})).To(Succeed())
		oldWork := &unstructured.Unstructured{}
		oldWork.SetGroupVersionKind(fleet.ManifestWorkGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeEU, Name: workName}, oldWork)).NotTo(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseProvisioning))

		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeEU, Name: workName}, &platformv1beta1.PlacedAgentReport{})).NotTo(Succeed(),
			"withdrawing from a cluster deletes that cluster's report too")

		By("deleting the agent removes every ManifestWork before releasing the finalizer")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // deletes works
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // works gone: finalizer released
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1beta1.ManagedAgent{})).NotTo(Succeed())
		Expect(calls).To(BeEmpty(), "teardown of a placed agent must not run local sub-reconciler teardown either")
	})

	It("places a cluster-isolated tenant's agent only onto FleetClusters reserved for it, whatever the placement asks", func() {
		agentNS := createNamespace("fleet-isolated")
		shared, reserved := createNamespace("spoke-shared"), createNamespace("spoke-reserved")
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "isolated-tenant-" + randSuffix()},
			Spec: platformv1beta1.TenantSpec{IsolationMode: platformv1beta1.IsolationModeCluster, Residency: "eu"}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		// Both match the deprecated claims below and the jurisdiction; only one is the tenant's.
		fleetMember(shared, "EU", "", map[string]string{"tier": "gold"})
		fleetMember(reserved, "EU", tenant.Name, map[string]string{"tier": "gold"})

		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "isolated", Namespace: agentNS},
			Spec: platformv1beta1.ManagedAgentSpec{
				TenantRef: tenant.Name,
				Harness:   platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:     platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "mistral", Model: "m"},
				// The deprecated form, with a hand-written tenant claim (denied at admission). Here,
				// without the webhook, it proves the hub ignores the claim rather than trusting it.
				Placement: &platformv1beta1.PlacementSpec{NumberOfClusters: 2, RequiredClaims: []platformv1beta1.PlacementClaim{
					{Name: "tier", Values: []string{"gold"}},
					{Name: fleet.TenantClaim, Values: []string{"someone-else"}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), SubReconcilers: recordingSubReconcilers(new([]string), subreconcilers.Reconciled("Ok"))}
		key := types.NamespacedName{Namespace: agentNS, Name: ma.Name}
		reconcileAgent := func() *platformv1beta1.ManagedAgent {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got
		}
		reconcileAgent() // finalizer
		got := reconcileAgent()
		Expect(got.Status.Placement.Clusters).To(HaveLen(1))
		Expect(got.Status.Placement.Clusters[0].Cluster).To(Equal(reserved))
		placedCond := findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced)
		Expect(placedCond.Message).To(ContainSubstring("only 1 of 2 clusters are eligible"))
		work := &unstructured.Unstructured{}
		work.SetGroupVersionKind(fleet.ManifestWorkGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: shared, Name: fleet.WorkName(agentNS, ma.Name)}, work)).NotTo(Succeed(),
			"the shared member matches on jurisdiction and labels alone and must never receive it")

		By("the reserved member stops being Ready: the agent is withdrawn rather than moved to the shared one")
		setFleetMemberReady(&platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: reserved}}, false)
		got = reconcileAgent()
		Expect(got.Status.Placement.Clusters).To(BeEmpty())
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced).Reason).To(Equal("NoMatchingClusters"))
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	})

	It("rejects adding placement to an existing agent", func() {
		agentNS := createNamespace("fleet-transition")
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: agentNS},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		ma.Spec.Placement = &platformv1beta1.PlacementSpec{}
		err := k8sClient.Update(ctx, ma)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("placement cannot be added to or removed"))
	})
})

// setFleetMemberReady writes a FleetCluster's Ready (and Consistent) condition as the
// FleetCluster reconciler would.
func setFleetMemberReady(fc *platformv1beta1.FleetCluster, ready bool) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fc), fc)).To(Succeed())
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionReady, Status: status, Reason: "Test"})
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionConsistent, Status: metav1.ConditionTrue, Reason: "Test"})
	Expect(k8sClient.Status().Update(ctx, fc)).To(Succeed())
}
