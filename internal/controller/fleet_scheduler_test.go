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
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

// member is a FleetCluster for scheduler tests; mutate tweaks it.
func member(name, jurisdiction string, mutate ...func(*platformv1beta1.FleetCluster)) platformv1beta1.FleetCluster {
	fc := fleetClusterFor(name, jurisdiction, "", "")
	fc.Name = name
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Test"})
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionConsistent, Status: metav1.ConditionTrue, Reason: "Test"})
	for _, m := range mutate {
		m(fc)
	}
	return *fc
}

func notReady(fc *platformv1beta1.FleetCluster) {
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionFalse, Reason: "Test"})
}
func inconsistent(fc *platformv1beta1.FleetCluster) {
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionConsistent, Status: metav1.ConditionFalse, Reason: "Test"})
}
func identityChanged(fc *platformv1beta1.FleetCluster) {
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: platformv1beta1.ReasonIdentityChanged})
}
func cordoned(fc *platformv1beta1.FleetCluster) { fc.Spec.Cordoned = true }
func outdated(fc *platformv1beta1.FleetCluster) {
	meta.SetStatusCondition(&fc.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionCompatible, Status: metav1.ConditionFalse, Reason: "Test"})
}
func thirdParty(fc *platformv1beta1.FleetCluster) {
	fc.Spec.Operator = platformv1beta1.FleetClusterOperatorThirdParty
}
func reservedFor(tenant string) func(*platformv1beta1.FleetCluster) {
	return func(fc *platformv1beta1.FleetCluster) { fc.Spec.Tenant = tenant }
}
func labelled(k, v string) func(*platformv1beta1.FleetCluster) {
	return func(fc *platformv1beta1.FleetCluster) {
		if fc.Spec.Labels == nil {
			fc.Spec.Labels = map[string]string{}
		}
		fc.Spec.Labels[k] = v
	}
}

func runs(classes ...string) func(*platformv1beta1.FleetCluster) {
	return func(fc *platformv1beta1.FleetCluster) { fc.Spec.SandboxClasses = classes }
}
func classesNotReady(classes ...string) func(*platformv1beta1.FleetCluster) {
	return func(fc *platformv1beta1.FleetCluster) {
		fc.Status.Reported = &platformv1beta1.FleetClusterReported{SandboxClassesNotReady: classes}
	}
}

func TestScheduleFleet(t *testing.T) {
	gold := labels.SelectorFromSet(labels.Set{"tier": "gold"})
	cases := []struct {
		name     string
		s        fleetSchedule
		clusters []platformv1beta1.FleetCluster
		want     []string
		excluded map[string]int
	}{
		{"residency filters by the record's jurisdiction, case-insensitively",
			fleetSchedule{count: 5, jurisdiction: "EU"},
			[]platformv1beta1.FleetCluster{member("eu-a", "eu"), member("us-a", "US"), member("none", "")},
			[]string{"eu-a"}, map[string]int{excludedJurisdiction: 2}},
		{"a jurisdiction the provider policy denies is excluded, case-insensitively, even where the agent runs now",
			fleetSchedule{count: 5, denied: []string{"PRC"}, currentlyPlaced: []string{"cn-a"}},
			[]platformv1beta1.FleetCluster{member("eu-a", "EU"), member("cn-a", "prc"), member("none", "")},
			[]string{"eu-a", "none"}, map[string]int{excludedDenied: 1}},
		{"an outdated operator keeps its agents and takes no new ones",
			fleetSchedule{count: 5, currentlyPlaced: []string{"old-a"}},
			[]platformv1beta1.FleetCluster{member("old-a", "EU", outdated), member("old-b", "EU", outdated), member("new", "EU")},
			[]string{"new", "old-a"}, map[string]int{excludedOutdated: 1}},
		{"an unconstrained agent may use a cluster with no jurisdiction",
			fleetSchedule{count: 5},
			[]platformv1beta1.FleetCluster{member("eu-a", "EU"), member("none", "")},
			[]string{"eu-a", "none"}, map[string]int{}},
		{"reservation is exclusive both ways",
			fleetSchedule{count: 5, reservedFor: "acme"},
			[]platformv1beta1.FleetCluster{member("shared", "EU"), member("acme", "EU", reservedFor("acme")), member("globex", "EU", reservedFor("globex"))},
			[]string{"acme"}, map[string]int{excludedReservation: 2}},
		{"no reserved cluster for an unisolated agent",
			fleetSchedule{count: 5},
			[]platformv1beta1.FleetCluster{member("shared", "EU"), member("acme", "EU", reservedFor("acme"))},
			[]string{"shared"}, map[string]int{excludedReservation: 1}},
		{"third-party clusters need the tenant's opt-in",
			fleetSchedule{count: 5},
			[]platformv1beta1.FleetCluster{member("ours", "EU"), member("theirs", "EU", thirdParty)},
			[]string{"ours"}, map[string]int{excludedThirdParty: 1}},
		{"with the opt-in, third-party clusters are eligible",
			fleetSchedule{count: 5, allowThirdParty: true},
			[]platformv1beta1.FleetCluster{member("ours", "EU"), member("theirs", "EU", thirdParty)},
			[]string{"ours", "theirs"}, map[string]int{}},
		{"the selector matches spec.labels and derived labels",
			fleetSchedule{count: 5, selector: gold},
			[]platformv1beta1.FleetCluster{member("gold", "EU", labelled("tier", "gold")), member("plain", "EU")},
			[]string{"gold"}, map[string]int{excludedSelector: 1}},
		{"an agent naming a sandbox class goes only where the class is asserted, even off a cluster it runs on now",
			fleetSchedule{count: 5, sandboxClass: "microvm", currentlyPlaced: []string{"dropped"}},
			[]platformv1beta1.FleetCluster{member("vm", "EU", runs("gvisor", "microvm")), member("plain", "EU", runs("gvisor")),
				member("dropped", "EU"), member("none", "EU")},
			[]string{"vm"}, map[string]int{excludedSandboxClass: 3}},
		{"a class asserted but not Ready stops new placements of agents naming it, not ones already there",
			fleetSchedule{count: 5, sandboxClass: "microvm", currentlyPlaced: []string{"running"}},
			[]platformv1beta1.FleetCluster{member("running", "EU", runs("microvm"), classesNotReady("microvm")),
				member("new", "EU", runs("microvm"), classesNotReady("microvm")), member("ok", "EU", runs("microvm"))},
			[]string{"ok", "running"}, map[string]int{excludedClassNotReady: 1}},
		{"another class not Ready there does not stop an agent naming no class or a Ready one",
			fleetSchedule{count: 5, sandboxClass: "gvisor"},
			[]platformv1beta1.FleetCluster{member("vm", "EU", runs("gvisor", "microvm"), classesNotReady("microvm"))},
			[]string{"vm"}, map[string]int{}},
		{"an agent naming no class ignores what clusters assert",
			fleetSchedule{count: 5},
			[]platformv1beta1.FleetCluster{member("vm", "EU", runs("microvm")), member("none", "EU")},
			[]string{"none", "vm"}, map[string]int{}},
		{"a record being deleted is never chosen",
			fleetSchedule{count: 5, currentlyPlaced: []string{"leaving"}},
			[]platformv1beta1.FleetCluster{member("leaving", "EU", func(fc *platformv1beta1.FleetCluster) {
				now := metav1.Now()
				fc.DeletionTimestamp = &now
			}), member("staying", "EU")},
			[]string{"staying"}, map[string]int{excludedNotReady: 1}},
		{"a Karmada cluster whose identity changed keeps its agents and takes no new ones",
			fleetSchedule{count: 5, currentlyPlaced: []string{"frozen-current"}},
			[]platformv1beta1.FleetCluster{
				member("frozen-current", "EU", identityChanged), member("frozen-new", "EU", identityChanged),
			},
			[]string{"frozen-current"}, map[string]int{excludedNotReady: 1}},
		{"not-Ready clusters are never chosen, current or not",
			fleetSchedule{count: 5, currentlyPlaced: []string{"down"}},
			[]platformv1beta1.FleetCluster{member("down", "EU", notReady), member("up", "EU")},
			[]string{"up"}, map[string]int{excludedNotReady: 1}},
		{"cordoned and inconsistent clusters keep what they run but take nothing new",
			fleetSchedule{count: 5, currentlyPlaced: []string{"cordoned-current", "inconsistent-current"}},
			[]platformv1beta1.FleetCluster{
				member("cordoned-current", "EU", cordoned), member("cordoned-new", "EU", cordoned),
				member("inconsistent-current", "EU", inconsistent), member("inconsistent-new", "EU", inconsistent),
			},
			[]string{"cordoned-current", "inconsistent-current"}, map[string]int{excludedCordoned: 1, excludedInconsistent: 1}},
		{"current placements are kept before new ones fill the count",
			fleetSchedule{agentUID: "uid-1", count: 2, currentlyPlaced: []string{"c"}},
			[]platformv1beta1.FleetCluster{member("a", "EU"), member("b", "EU"), member("c", "EU"), member("d", "EU")},
			nil, map[string]int{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := scheduleFleet(c.s, c.clusters)
			if c.want != nil && !slices.Equal(got.chosen, c.want) {
				t.Errorf("chosen = %v, want %v", got.chosen, c.want)
			}
			if c.want == nil {
				if len(got.chosen) != c.s.count || !slices.Contains(got.chosen, "c") {
					t.Errorf("chosen = %v, want %d clusters including the current one", got.chosen, c.s.count)
				}
			}
			for reason, n := range c.excluded {
				if got.excluded[reason] != n {
					t.Errorf("excluded[%q] = %d, want %d (all: %v)", reason, got.excluded[reason], n, got.excluded)
				}
			}
			if len(c.excluded) == 0 && len(got.excluded) != 0 {
				t.Errorf("excluded = %v, want none", got.excluded)
			}
		})
	}
}

func TestScheduleFleetIsStableAndSpreads(t *testing.T) {
	clusters := make([]platformv1beta1.FleetCluster, 0, 10)
	for i := range 10 {
		clusters = append(clusters, member(fmt.Sprintf("c%d", i), "EU"))
	}
	first := scheduleFleet(fleetSchedule{agentUID: "agent-a", count: 1}, clusters).chosen
	for range 5 {
		if again := scheduleFleet(fleetSchedule{agentUID: "agent-a", count: 1}, clusters).chosen; !slices.Equal(again, first) {
			t.Fatalf("not stable: %v then %v", first, again)
		}
	}
	seen := map[string]bool{}
	for i := range 20 {
		seen[scheduleFleet(fleetSchedule{agentUID: fmt.Sprintf("agent-%d", i), count: 1}, clusters).chosen[0]] = true
	}
	if len(seen) < 4 {
		t.Errorf("20 agents landed on only %d of 10 clusters: %v", len(seen), seen)
	}
}

func TestPlacementSelector(t *testing.T) {
	fc := member("eu", "EU", labelled("tier", "gold"))
	fc.Spec.Region = "eu-west"
	fc.Status.ClusterSet = "agentidp-fleet"
	set := fleetClusterLabels(&fc)

	deprecated := &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet", RequiredClaims: []platformv1beta1.PlacementClaim{
		{Name: fleet.RegionClaim, Values: []string{"eu-west"}},
		{Name: fleet.JurisdictionClaim, Values: []string{"EU"}},
		{Name: "tier", Values: []string{"gold"}},
		{Name: fleet.TenantClaim, Values: []string{"ignored"}},
	}}
	sel, err := placementSelector(deprecated)
	if err != nil || !sel.Matches(set) {
		t.Fatalf("deprecated fields: %v, %v does not match %v", err, sel, set)
	}
	if strings.Contains(sel.String(), fleet.TenantClaim) {
		t.Errorf("the platform-owned tenant claim must not reach the selector: %s", sel)
	}
	deprecated.ClusterSet = "elsewhere"
	if sel, _ := placementSelector(deprecated); sel.Matches(set) {
		t.Error("a different ClusterSet must not match")
	}

	selector, err := placementSelector(&platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{platformv1beta1.FleetLabelBackend: "ocm", platformv1beta1.FleetLabelOperator: "Platform"},
	}})
	fc.Spec.Operator = platformv1beta1.FleetClusterOperatorPlatform
	if err != nil || !selector.Matches(fleetClusterLabels(&fc)) {
		t.Errorf("derived backend and operator labels: %v, %v", err, selector)
	}
}
