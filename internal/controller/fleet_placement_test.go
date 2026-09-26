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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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

	decide := decidePlacement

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

	It("places an EU tenant's agent only through an EU-constrained Placement, propagates its graph, feeds status back, re-places, and tears down", func() {
		agentNS := createNamespace("fleet-agents")
		spokeEU, spokeUS := createNamespace("spoke-eu"), createNamespace("spoke-us")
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
				Placement: &platformv1beta1.PlacementSpec{
					ClusterSet:     "agentidp-fleet",
					RequiredClaims: []platformv1beta1.PlacementClaim{{Name: "region.agentidp.io", Values: []string{"eu-west"}}},
				},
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

		By("no decision yet: the ClusterSet is bound, the Placement demands the residency jurisdiction, nothing runs locally")
		got := reconcileAgent()
		Expect(calls).To(BeEmpty(), "a placed agent must never run on the hub")
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced).Reason).To(Equal("NoMatchingClusters"))
		Expect(got.Status.Placement.Jurisdiction).To(Equal("EU"))

		binding := &unstructured.Unstructured{}
		binding.SetGroupVersionKind(fleet.ManagedClusterSetBindingGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: agentNS, Name: "agentidp-fleet"}, binding)).To(Succeed())
		placement := &unstructured.Unstructured{}
		placement.SetGroupVersionKind(fleet.PlacementGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: agentNS, Name: fleet.PlacementName(ma.Name)}, placement)).To(Succeed())
		Expect(placement.GetOwnerReferences()).To(HaveLen(1))
		preds, _, _ := unstructured.NestedSlice(placement.Object, "spec", "predicates")
		exprs, _, _ := unstructured.NestedSlice(preds[0].(map[string]any), "requiredClusterSelector", "claimSelector", "matchExpressions")
		Expect(exprs).To(ConsistOf(
			map[string]any{"key": fleet.JurisdictionClaim, "operator": "In", "values": []any{"EU"}},
			map[string]any{"key": "region.agentidp.io", "operator": "In", "values": []any{"eu-west"}},
			// A namespace-isolated tenant's agent never lands on a cluster reserved for someone.
			map[string]any{"key": fleet.TenantClaim, "operator": "DoesNotExist"},
		))

		By("OCM decides the EU spoke: a ManifestWork carries the agent graph there, without spec.placement")
		decide(agentNS, fleet.PlacementName(ma.Name), spokeEU)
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

		By("the spoke feeds back Ready: the hub agent is Ready")
		feedBack(spokeEU, workName, agentNS, ma.Name, "Ready", "True")
		got = reconcileAgent()
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
		Expect(got.Status.Placement.Clusters).To(Equal([]platformv1beta1.ClusterPlacementStatus{
			{Cluster: spokeEU, Applied: true, Phase: "Ready", Ready: "True"},
		}))
		Expect(conditionTrue(got.Status.Conditions, platformv1beta1.ConditionReady)).To(BeTrue())

		By("the decision moves to another cluster: the old work is withdrawn and a new one created")
		decide(agentNS, fleet.PlacementName(ma.Name), spokeUS)
		got = reconcileAgent()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeUS, Name: workName}, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "work.open-cluster-management.io/v1", "kind": "ManifestWork"}})).To(Succeed())
		oldWork := &unstructured.Unstructured{}
		oldWork.SetGroupVersionKind(fleet.ManifestWorkGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: spokeEU, Name: workName}, oldWork)).NotTo(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseProvisioning))

		By("deleting the agent removes every ManifestWork before releasing the finalizer")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // deletes works
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // works gone: finalizer released
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1beta1.ManagedAgent{})).NotTo(Succeed())
		Expect(calls).To(BeEmpty(), "teardown of a placed agent must not run local sub-reconciler teardown either")
	})

	It("places a cluster-isolated tenant's agent only onto clusters claiming that tenant, and fails it when the tenant's ClusterSet moves", func() {
		agentNS := createNamespace("fleet-isolated")
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "isolated-tenant-" + randSuffix()},
			Spec: platformv1beta1.TenantSpec{
				IsolationMode: platformv1beta1.IsolationModeCluster,
				Placement:     &platformv1beta1.TenantPlacementSpec{ClusterSet: "tenant-acme"},
				Residency:     "eu",
			}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "isolated", Namespace: agentNS},
			Spec: platformv1beta1.ManagedAgentSpec{
				TenantRef: tenant.Name,
				Harness:   platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:     platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "mistral", Model: "m"},
				// A hand-written tenant claim is denied at admission; here, without the webhook,
				// it proves the hub replaces rather than trusts it.
				Placement: &platformv1beta1.PlacementSpec{ClusterSet: "tenant-acme",
					RequiredClaims: []platformv1beta1.PlacementClaim{{Name: fleet.TenantClaim, Values: []string{"someone-else"}}}},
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
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced).Reason).To(Equal("NoMatchingClusters"))

		placement := &unstructured.Unstructured{}
		placement.SetGroupVersionKind(fleet.PlacementGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: agentNS, Name: fleet.PlacementName(ma.Name)}, placement)).To(Succeed())
		preds, _, _ := unstructured.NestedSlice(placement.Object, "spec", "predicates")
		exprs, _, _ := unstructured.NestedSlice(preds[0].(map[string]any), "requiredClusterSelector", "claimSelector", "matchExpressions")
		Expect(exprs).To(ConsistOf(
			map[string]any{"key": fleet.JurisdictionClaim, "operator": "In", "values": []any{"EU"}},
			map[string]any{"key": fleet.TenantClaim, "operator": "In", "values": []any{tenant.Name}},
		), "the tenant's own name replaces the hand-written claim; residency still applies")

		By("the Tenant's reserved ClusterSet changes under an admitted agent: the agent fails rather than being placed elsewhere")
		tenant.Spec.Placement.ClusterSet = "tenant-acme-v2"
		Expect(k8sClient.Update(ctx, tenant)).To(Succeed())
		got = reconcileAgent()
		placed := findCondition(got.Status.Conditions, platformv1beta1.ConditionPlaced)
		Expect(placed.Reason).To(Equal("ReservedClusterSetMismatch"))
		Expect(placed.Message).To(ContainSubstring(`isolated to ClusterSet "tenant-acme-v2"`))
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseFailed))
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
		ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet"}
		err := k8sClient.Update(ctx, ma)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("placement cannot be added to or removed"))
	})
})

// decidePlacement simulates OCM's placement controller writing a PlacementDecision for
// placement in ns, selecting clusters.
func decidePlacement(ns, placement string, clusters ...string) {
	name := placement + "-decision-1"
	d := &unstructured.Unstructured{}
	d.SetGroupVersionKind(fleet.PlacementDecisionGVK)
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, d)
	if err != nil {
		d.SetName(name)
		d.SetNamespace(ns)
		d.SetLabels(map[string]string{fleet.PlacementLabel: placement})
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
	}
	entries := make([]any, 0, len(clusters))
	for _, c := range clusters {
		entries = append(entries, map[string]any{"clusterName": c, "reason": "matched"})
	}
	Expect(unstructured.SetNestedSlice(d.Object, entries, "status", "decisions")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
}
