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
	"hash/fnv"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

// The hub's fleet scheduler (Fleet v2 F2). It decides which member clusters run a placed agent
// from the hub's own FleetCluster records only; the backends (OCM today) deliver to whatever it
// decides. Nothing a cluster says about itself is an input.

// Why a cluster was not chosen, counted in the Placed condition's message.
const (
	excludedNotReady      = "not Ready"
	excludedReservation   = "reserved for another tenant, or not for this one"
	excludedJurisdiction  = "outside the required jurisdiction"
	excludedDenied        = "in a jurisdiction the provider policy denies"
	excludedThirdParty    = "run by a third party, which the tenant does not allow"
	excludedSelector      = "not matching the selector"
	excludedCordoned      = "cordoned"
	excludedInconsistent  = "contradicted by the cluster's own claims"
	excludedOutdated      = "running an operator older than the hub's minimum"
	excludedSandboxClass  = "not running the agent's sandbox class"
	excludedClassNotReady = "the agent's sandbox class is not Ready there"
)

// fleetSchedule is what the scheduler needs to know about one placed agent.
type fleetSchedule struct {
	// agentUID seeds the stable order new clusters are taken in, so agents spread out.
	agentUID string
	count    int
	selector labels.Selector
	// jurisdiction is the one residency requires, "" when unconstrained.
	jurisdiction string
	// denied are the jurisdictions the agent's ProviderPolicy denies.
	denied []string
	// reservedFor is the tenant name when the agent's tenant is cluster-isolated.
	reservedFor     string
	allowThirdParty bool
	// sandboxClass is the SandboxClass the agent names, "" for none: only clusters asserting it.
	sandboxClass    string
	currentlyPlaced []string
}

// fleetDecision is which FleetClusters run the agent, and why the others don't.
type fleetDecision struct {
	chosen   []string
	excluded map[string]int
}

// message summarises the exclusions, most common first.
func (d fleetDecision) message() string {
	reasons := make([]string, 0, len(d.excluded))
	for r := range d.excluded {
		reasons = append(reasons, r)
	}
	slices.SortFunc(reasons, func(a, b string) int {
		if d.excluded[a] != d.excluded[b] {
			return d.excluded[b] - d.excluded[a]
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		parts = append(parts, fmt.Sprintf("%d %s", d.excluded[r], r))
	}
	return strings.Join(parts, ", ")
}

// frozen reports whether fc's Ready condition is False only because its Karmada identity changed.
func frozen(fc *platformv1beta1.FleetCluster) bool {
	ready := meta.FindStatusCondition(fc.Status.Conditions, platformv1beta1.ConditionReady)
	return ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == platformv1beta1.ReasonIdentityChanged
}

// fleetClusterLabels is the label set a placement selector matches: the record's own labels plus
// the derived fleet.agentidp.io/ ones.
func fleetClusterLabels(fc *platformv1beta1.FleetCluster) labels.Set {
	set := labels.Set{}
	maps.Copy(set, fc.Spec.Labels)
	derived := map[string]string{
		platformv1beta1.FleetLabelJurisdiction: fc.Spec.Jurisdiction,
		platformv1beta1.FleetLabelRegion:       fc.Spec.Region,
		platformv1beta1.FleetLabelOperator:     fc.Spec.Operator,
		platformv1beta1.FleetLabelClusterSet:   fc.Status.ClusterSet,
	}
	derived[platformv1beta1.FleetLabelBackend], _ = fc.Spec.Backend.Name()
	for k, v := range derived {
		if v != "" {
			set[k] = v
		}
	}
	return set
}

// placementSelector is the selector a placement asks for: clusterSelector, or the deprecated
// clusterSet and requiredClaims mapped onto the same labels.
func placementSelector(p *platformv1beta1.PlacementSpec) (labels.Selector, error) {
	if p.ClusterSelector != nil {
		return metav1.LabelSelectorAsSelector(p.ClusterSelector)
	}
	sel := labels.NewSelector()
	add := func(key string, values ...string) error {
		req, err := labels.NewRequirement(key, selection.In, values)
		if err != nil {
			return err
		}
		sel = sel.Add(*req)
		return nil
	}
	if p.ClusterSet != "" {
		if err := add(platformv1beta1.FleetLabelClusterSet, p.ClusterSet); err != nil {
			return nil, err
		}
	}
	for _, claim := range p.RequiredClaims {
		key := claim.Name
		switch claim.Name {
		case fleet.TenantClaim:
			continue // platform-owned: reservation comes from the tenant
		case fleet.JurisdictionClaim:
			key = platformv1beta1.FleetLabelJurisdiction
		case fleet.RegionClaim:
			key = platformv1beta1.FleetLabelRegion
		}
		if err := add(key, claim.Values...); err != nil {
			return nil, fmt.Errorf("requiredClaims %s: %w", claim.Name, err)
		}
	}
	return sel, nil
}

// scheduleFleet chooses up to s.count clusters. A cluster is eligible when it is Ready, reserved
// exactly as the tenant requires, in the required jurisdiction and not a denied one, allowed by the tenant's
// third-party setting and matched by the selector. Clusters already running the agent keep it
// while eligible (a cordon, a disagreeing cluster or an outdated operator stops only new
// placements); the rest are filled in an order seeded by the agent's UID.
func scheduleFleet(s fleetSchedule, clusters []platformv1beta1.FleetCluster) fleetDecision {
	d := fleetDecision{excluded: map[string]int{}}
	var keep, fresh []string
	for i := range clusters {
		fc := &clusters[i]
		reason := ""
		current := slices.Contains(s.currentlyPlaced, fc.Name)
		switch {
		case !fc.DeletionTimestamp.IsZero():
			reason = excludedNotReady
		case current && frozen(fc):
			// A Karmada cluster re-registered under the recorded name: keep what runs there, place
			// nothing new, until a fleet admin re-records it.
		case !meta.IsStatusConditionTrue(fc.Status.Conditions, platformv1beta1.ConditionReady):
			reason = excludedNotReady
		case fc.Spec.Tenant != s.reservedFor:
			reason = excludedReservation
		case s.jurisdiction != "" && !strings.EqualFold(fc.Spec.Jurisdiction, s.jurisdiction):
			reason = excludedJurisdiction
		case slices.ContainsFunc(s.denied, func(j string) bool { return strings.EqualFold(j, fc.Spec.Jurisdiction) }):
			reason = excludedDenied
		case fc.Spec.Operator == platformv1beta1.FleetClusterOperatorThirdParty && !s.allowThirdParty:
			reason = excludedThirdParty
		case s.selector != nil && !s.selector.Matches(fleetClusterLabels(fc)):
			reason = excludedSelector
		case s.sandboxClass != "" && !slices.Contains(fc.Spec.SandboxClasses, s.sandboxClass):
			reason = excludedSandboxClass
		}
		if reason != "" {
			d.excluded[reason]++
			continue
		}
		if current {
			keep = append(keep, fc.Name)
			continue
		}
		switch {
		case fc.Spec.Cordoned:
			d.excluded[excludedCordoned]++
		case meta.IsStatusConditionFalse(fc.Status.Conditions, platformv1beta1.ConditionConsistent):
			d.excluded[excludedInconsistent]++
		case s.sandboxClass != "" && fc.Status.Reported != nil && slices.Contains(fc.Status.Reported.SandboxClassesNotReady, s.sandboxClass):
			d.excluded[excludedClassNotReady]++
		case meta.IsStatusConditionFalse(fc.Status.Conditions, platformv1beta1.ConditionCompatible):
			d.excluded[excludedOutdated]++
		default:
			fresh = append(fresh, fc.Name)
		}
	}
	rank := func(name string) uint64 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s.agentUID + "/" + name))
		return h.Sum64()
	}
	byRank := func(a, b string) int {
		ra, rb := rank(a), rank(b)
		switch {
		case ra < rb:
			return -1
		case ra > rb:
			return 1
		}
		return strings.Compare(a, b)
	}
	slices.SortFunc(keep, byRank)
	slices.SortFunc(fresh, byRank)
	d.chosen = append(keep, fresh...)
	if len(d.chosen) > s.count {
		d.chosen = d.chosen[:s.count]
	}
	slices.Sort(d.chosen)
	return d
}
