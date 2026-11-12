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
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

func fleetClusterFor(managedCluster, jurisdiction, region, tenant string) *platformv1beta1.FleetCluster {
	return &platformv1beta1.FleetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: managedCluster, Generation: 3},
		Spec: platformv1beta1.FleetClusterSpec{
			Backend:      platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: managedCluster}},
			Jurisdiction: jurisdiction, Region: region, Tenant: tenant,
		},
	}
}

func TestFleetClusterConditions(t *testing.T) {
	healthy := fleetClusterObservation{found: true, available: true, availableReason: platformv1beta1.ReasonManagedClusterReady,
		availableMessage: "ok", tenantFound: true}
	withClaims := func(o fleetClusterObservation, claims map[string]string) fleetClusterObservation {
		o.claims = claims
		return o
	}
	unavailable := func(reason string, found bool) fleetClusterObservation {
		return fleetClusterObservation{found: found, availableReason: reason, availableMessage: reason, tenantFound: true}
	}
	blocked := func(reason string) fleetClusterObservation {
		o := healthy
		o.availableReason = platformv1beta1.ReasonKarmadaClusterReady
		o.blockedReason, o.blockedMessage = reason, reason
		return o
	}
	runsClasses := func(classes ...string) *platformv1beta1.FleetCluster {
		fc := fleetClusterFor("eu", "EU", "", "")
		fc.Spec.SandboxClasses = classes
		return fc
	}
	cases := []struct {
		name                          string
		fc                            *platformv1beta1.FleetCluster
		obs                           fleetClusterObservation
		available, consistent, ready  metav1.ConditionStatus
		readyReason, consistentReason string
	}{
		{"healthy and agreeing", fleetClusterFor("eu", "EU", "eu-west", ""),
			withClaims(healthy, map[string]string{fleet.JurisdictionClaim: "eu", fleet.RegionClaim: "EU-WEST"}),
			"True", "True", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeAgrees},
		{"claims it does not make are no disagreement", fleetClusterFor("eu", "EU", "eu-west", "acme"), healthy,
			"True", "True", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeAgrees},
		{"a spoke claiming another jurisdiction stays Ready but inconsistent", fleetClusterFor("eu", "EU", "", ""),
			withClaims(healthy, map[string]string{fleet.JurisdictionClaim: "US"}),
			"True", "False", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeDisagrees},
		{"a tenant claim on an unreserved record disagrees", fleetClusterFor("eu", "EU", "", ""),
			withClaims(healthy, map[string]string{fleet.TenantClaim: "acme"}),
			"True", "False", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeDisagrees},
		{"a backend label contradicting the record's label disagrees; one the record does not set does not",
			func() *platformv1beta1.FleetCluster {
				fc := fleetClusterFor("eu", "EU", "", "")
				fc.Spec.Labels = map[string]string{"tier": "gold"}
				return fc
			}(),
			func() fleetClusterObservation {
				o := healthy
				o.labels = map[string]string{"tier": "silver", "team": "x"}
				return o
			}(),
			"True", "False", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeDisagrees},
		{"an asserted sandbox class the spoke reports not Ready is no disagreement", runsClasses("gvisor", "microvm"),
			withClaims(healthy, map[string]string{fleet.SandboxClassesClaim: "gvisor,substrate-gvisor"}),
			"True", "True", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeAgrees},
		{"a spoke may run classes the record does not assert", runsClasses("gvisor"),
			withClaims(healthy, map[string]string{fleet.SandboxClassesClaim: "gvisor,substrate-gvisor"}),
			"True", "True", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeAgrees},
		{"a truncated class list cannot say one is missing", runsClasses("zzz"),
			withClaims(healthy, map[string]string{fleet.SandboxClassesClaim: "gvisor,..."}),
			"True", "True", "True", platformv1beta1.ReasonManagedClusterReady, platformv1beta1.ReasonSpokeAgrees},
		{"no OCM on the hub", fleetClusterFor("eu", "EU", "", ""), unavailable(platformv1beta1.ReasonBackendNotInstalled, false),
			"False", "True", "False", platformv1beta1.ReasonBackendNotInstalled, platformv1beta1.ReasonSpokeAgrees},
		{"no such ManagedCluster", fleetClusterFor("eu", "EU", "", ""), unavailable(platformv1beta1.ReasonManagedClusterNotFound, false),
			"False", "True", "False", platformv1beta1.ReasonManagedClusterNotFound, platformv1beta1.ReasonSpokeAgrees},
		{"ManagedCluster not available", fleetClusterFor("eu", "EU", "", ""), unavailable(platformv1beta1.ReasonManagedClusterNotReady, true),
			"False", "True", "False", platformv1beta1.ReasonManagedClusterNotReady, platformv1beta1.ReasonSpokeAgrees},
		{"no Karmada control plane configured", fleetClusterFor("eu", "EU", "", ""), unavailable(platformv1beta1.ReasonBackendNotConfigured, false),
			"False", "True", "False", platformv1beta1.ReasonBackendNotConfigured, platformv1beta1.ReasonSpokeAgrees},
		{"a Karmada cluster re-registered under the recorded name is frozen", fleetClusterFor("eu", "EU", "", ""),
			blocked(platformv1beta1.ReasonIdentityChanged),
			"True", "True", "False", platformv1beta1.ReasonIdentityChanged, platformv1beta1.ReasonSpokeAgrees},
		{"a Push-mode Karmada cluster is refused", fleetClusterFor("eu", "EU", "", ""),
			blocked(platformv1beta1.ReasonPushModeRefused),
			"True", "True", "False", platformv1beta1.ReasonPushModeRefused, platformv1beta1.ReasonSpokeAgrees},
		{"a second record of the same cluster", fleetClusterFor("eu", "US", "", ""),
			func() fleetClusterObservation { o := healthy; o.duplicateOf = "eu-first"; return o }(),
			"True", "True", "False", platformv1beta1.ReasonDuplicateBackend, platformv1beta1.ReasonSpokeAgrees},
		{"reserved for a missing tenant", fleetClusterFor("eu", "EU", "", "ghost"),
			func() fleetClusterObservation { o := healthy; o.tenantFound = false; return o }(),
			"True", "True", "False", platformv1beta1.ReasonTenantNotFound, platformv1beta1.ReasonSpokeAgrees},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, conds := fleetClusterConditions(c.fc, c.obs)
			byType := map[string]metav1.Condition{}
			for _, cond := range conds {
				byType[cond.Type] = cond
				if cond.ObservedGeneration != 3 {
					t.Errorf("%s: observedGeneration %d, want 3", cond.Type, cond.ObservedGeneration)
				}
			}
			for typ, want := range map[string]metav1.ConditionStatus{
				platformv1beta1.ConditionAvailable: c.available, platformv1beta1.ConditionConsistent: c.consistent, platformv1beta1.ConditionReady: c.ready,
			} {
				if got := byType[typ].Status; got != want {
					t.Errorf("%s = %s (%s), want %s", typ, got, byType[typ].Message, want)
				}
			}
			if got := byType[platformv1beta1.ConditionReady].Reason; got != c.readyReason {
				t.Errorf("Ready reason = %s, want %s", got, c.readyReason)
			}
			if got := byType[platformv1beta1.ConditionConsistent].Reason; got != c.consistentReason {
				t.Errorf("Consistent reason = %s, want %s", got, c.consistentReason)
			}
		})
	}
}

func TestSandboxClassesNotReady(t *testing.T) {
	healthy := fleetClusterObservation{found: true, available: true, availableReason: platformv1beta1.ReasonManagedClusterReady,
		availableMessage: "ok", tenantFound: true}
	runs := func(classes ...string) *platformv1beta1.FleetCluster {
		fc := fleetClusterFor("eu", "EU", "", "")
		fc.Spec.SandboxClasses = classes
		return fc
	}
	for _, c := range []struct {
		name  string
		fc    *platformv1beta1.FleetCluster
		claim *string
		want  []string
	}{
		{"asserted and claimed Ready", runs("gvisor"), ptr.To("gvisor,substrate-gvisor"), nil},
		{"asserted and missing from a complete claim", runs("gvisor", "microvm"), ptr.To("gvisor,substrate-gvisor"), []string{"microvm"}},
		{"asserted on a spoke claiming none", runs("gvisor"), ptr.To("-"), []string{"gvisor"}},
		{"a truncated claim cannot say one is missing", runs("zzz"), ptr.To("gvisor,..."), nil},
		{"no claim (Karmada, or an older spoke)", runs("gvisor"), nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			obs := healthy
			if c.claim != nil {
				obs.claims = map[string]string{fleet.SandboxClassesClaim: *c.claim}
			}
			reported, conds := fleetClusterConditions(c.fc, obs)
			if got := reported.SandboxClassesNotReady; !slices.Equal(got, c.want) {
				t.Errorf("sandboxClassesNotReady = %v, want %v", got, c.want)
			}
			if !meta.IsStatusConditionTrue(conds, platformv1beta1.ConditionConsistent) {
				t.Errorf("Consistent is not True: a class mismatch must not make the cluster disagree")
			}
		})
	}
}

func TestCompatibleCondition(t *testing.T) {
	for _, c := range []struct {
		minimum, reported string
		status            metav1.ConditionStatus
		reason            string
	}{
		{"0.2.0", "0.2.0", metav1.ConditionTrue, platformv1beta1.ReasonOperatorCurrent},
		{"0.2.0", "0.3.1", metav1.ConditionTrue, platformv1beta1.ReasonOperatorCurrent},
		{"0.2.0", "0.1.9", metav1.ConditionFalse, platformv1beta1.ReasonOperatorOutdated},
		{"0.2.0", "", metav1.ConditionUnknown, platformv1beta1.ReasonOperatorVersionUnknown},
		{"0.2.0", "dev", metav1.ConditionUnknown, platformv1beta1.ReasonOperatorVersionUnknown},
		{"dev", "0.0.1", metav1.ConditionTrue, platformv1beta1.ReasonNoMinimumVersion},
		{"", "0.0.1", metav1.ConditionTrue, platformv1beta1.ReasonNoMinimumVersion},
	} {
		got := compatibleCondition(fleetClusterObservation{minVersion: c.minimum, operatorVersion: c.reported}, 1)
		if got.Status != c.status || got.Reason != c.reason {
			t.Errorf("minimum %q, reported %q: %s/%s, want %s/%s", c.minimum, c.reported, got.Status, got.Reason, c.status, c.reason)
		}
	}
	if !versionLess("0.1.0", "0.2.0") || versionLess("0.2.0", "0.1.0") || !versionLess("dev", "0.1.0") {
		t.Error("versionLess orders semantic versions, and puts a non-semantic one first")
	}
}

func TestOlderRecordOf(t *testing.T) {
	at := func(name, mc string, sec int64) platformv1beta1.FleetCluster {
		fc := fleetClusterFor(mc, "", "", "")
		fc.Name = name
		fc.CreationTimestamp = metav1.NewTime(time.Unix(sec, 0))
		return *fc
	}
	all := []platformv1beta1.FleetCluster{at("b", "eu", 10), at("a", "eu", 10), at("c", "eu", 5), at("us", "us", 1)}
	for name, want := range map[string]string{"c": "", "a": "c", "b": "c", "us": ""} {
		for i := range all {
			if all[i].Name == name {
				if got := olderRecordOf(&all[i], all); got != want {
					t.Errorf("olderRecordOf(%s) = %q, want %q", name, got, want)
				}
			}
		}
	}
}

var _ = Describe("FleetCluster reconciler", func() {
	It("reports a joined ManagedCluster Ready, and a spoke contradicting the record inconsistent without unreadying it", func() {
		mc := &unstructured.Unstructured{}
		mc.SetGroupVersionKind(fleet.ManagedClusterGVK)
		mc.SetName("fc-envtest-eu")
		Expect(unstructured.SetNestedField(mc.Object, true, "spec", "hubAcceptsClient")).To(Succeed())
		Expect(k8sClient.Create(ctx, mc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mc) })
		setStatus := func(jurisdiction string) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mc), mc)).To(Succeed())
			now := metav1.Now().UTC().Format(time.RFC3339)
			conds := make([]any, 0, 3)
			for _, t := range []string{"HubAcceptedManagedCluster", "ManagedClusterJoined", "ManagedClusterConditionAvailable"} {
				conds = append(conds, map[string]any{"type": t, "status": "True", "reason": "Test", "message": "", "lastTransitionTime": now})
			}
			Expect(unstructured.SetNestedSlice(mc.Object, conds, "status", "conditions")).To(Succeed())
			Expect(unstructured.SetNestedSlice(mc.Object, []any{
				map[string]any{"name": fleet.JurisdictionClaim, "value": jurisdiction},
			}, "status", "clusterClaims")).To(Succeed())
			Expect(k8sClient.Status().Update(ctx, mc)).To(Succeed())
		}
		setStatus("EU")

		fc := fleetClusterFor("fc-envtest-eu", "EU", "eu-west", "")
		fc.Generation = 0
		Expect(k8sClient.Create(ctx, fc)).To(Succeed())
		r := &FleetClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, fc)
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(fc)}) // releases the finalizer
		})
		Expect(fc.Spec.Operator).To(Equal(platformv1beta1.FleetClusterOperatorPlatform), "operator defaults to Platform")

		reconcileAndGet := func() *platformv1beta1.FleetCluster {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(fc)})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(placedRequeueInterval))
			got := &platformv1beta1.FleetCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fc), got)).To(Succeed())
			return got
		}
		got := reconcileAndGet()
		Expect(got.Finalizers).To(ContainElement(platformv1beta1.Finalizer), "deleting the record must first withdraw the reporter add-on")
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, platformv1beta1.ConditionReady)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, platformv1beta1.ConditionConsistent)).To(BeTrue())
		Expect(got.Status.Reported.Jurisdiction).To(Equal("EU"))

		setStatus("US")
		got = reconcileAndGet()
		consistent := meta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionConsistent)
		Expect(consistent.Status).To(Equal(metav1.ConditionFalse))
		Expect(consistent.Reason).To(Equal(platformv1beta1.ReasonSpokeDisagrees))
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, platformv1beta1.ConditionReady)).To(BeTrue(), "a disagreeing spoke does not move placement")

		By("the backend is immutable and reserved label keys are refused")
		got.Spec.Backend.OCM.ManagedCluster = "somewhere-else"
		err := k8sClient.Update(ctx, got)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("backend is immutable"))
		By("a Karmada record may take its cluster's new uid (re-approval), never another cluster")
		kfc := &platformv1beta1.FleetCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "fc-envtest-karmada"},
			Spec: platformv1beta1.FleetClusterSpec{Jurisdiction: "EU", Backend: platformv1beta1.FleetClusterBackend{
				Karmada: &platformv1beta1.FleetClusterKarmada{Cluster: "member-eu", UID: "uid-1"}}},
		}
		Expect(k8sClient.Create(ctx, kfc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, kfc) })
		kfc.Spec.Backend.Karmada.UID = "uid-2"
		Expect(k8sClient.Update(ctx, kfc)).To(Succeed())
		kfc.Spec.Backend.Karmada.Cluster = "member-us"
		err = k8sClient.Update(ctx, kfc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("only backend.karmada.uid may change"))
		both := fleetClusterFor("fc-envtest-both", "EU", "", "")
		both.Generation = 0
		both.Spec.Backend.Karmada = &platformv1beta1.FleetClusterKarmada{Cluster: "x", UID: "y"}
		err = k8sClient.Create(ctx, both)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exactly one of backend.ocm and backend.karmada"))

		bad := fleetClusterFor("fc-envtest-bad", "EU", "", "")
		bad.Generation = 0
		bad.Spec.Labels = map[string]string{"fleet.agentidp.io/jurisdiction": "US"}
		err = k8sClient.Create(ctx, bad)
		Expect(err).To(HaveOccurred())
		Expect(strings.Contains(err.Error(), "reserved")).To(BeTrue(), err.Error())
	})
})
