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
	"fmt"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
)

// collectFleet judges each member cluster by the agents placed on it.
func (e *EfficiencyEvaluator) collectFleet(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	var members platformv1beta1.FleetClusterList
	if err := e.Client.List(ctx, &members); err != nil {
		return nil, fmt.Errorf("listing FleetClusters: %w", err)
	}
	if len(members.Items) == 0 {
		return nil, nil
	}
	var agents platformv1beta1.ManagedAgentList
	if err := e.Client.List(ctx, &agents); err != nil {
		return nil, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	placed := map[string]int{}
	for i := range agents.Items {
		if p := agents.Items[i].Status.Placement; p != nil {
			for _, c := range p.Clusters {
				placed[c.Cluster]++
			}
		}
	}

	out := make([]targetResult, 0, len(members.Items))
	for i := range members.Items {
		member := &members.Items[i]
		if member.DeletionTimestamp != nil {
			continue
		}
		result := targetResult{owner: member}
		if placed[member.Name] == 0 {
			since := s.heldSince(member, string(platformv1beta1.FindingIdleCluster), member.Name)
			result.findings = observedSince(efficiency.FleetClusterFindings(efficiency.FleetClusterObservation{EmptyFor: s.now.Sub(since)}, s.windows), since)
		}
		out = append(out, result)
	}
	return out, nil
}
