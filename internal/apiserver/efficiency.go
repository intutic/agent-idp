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

package apiserver

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// EfficiencySummary is one EfficiencyReport as GET /efficiency returns it.
type EfficiencySummary struct {
	Namespace string                              `json:"namespace"`
	Name      string                              `json:"name"`
	Target    platformv1beta1.EfficiencyTargetRef `json:"target"`
	// Cluster and Operator are set on a member cluster's report. They come from this cluster's own
	// FleetCluster; the rest of such a report is the member's word.
	Cluster  string `json:"cluster,omitempty"`
	Operator string `json:"operator,omitempty"`
	// Evaluated is false while the target cannot be judged, and Reason then says why.
	Evaluated      bool                                 `json:"evaluated"`
	Reason         string                               `json:"reason,omitempty"`
	CostSource     platformv1beta1.EfficiencyCostSource `json:"costSource,omitempty"`
	MonthlyCost    *resource.Quantity                   `json:"monthlyCost,omitempty"`
	MonthlySavings *resource.Quantity                   `json:"monthlySavings,omitempty"`
	// CostPerMillionTokens is set on a model pool's report.
	CostPerMillionTokens *resource.Quantity                  `json:"costPerMillionTokens,omitempty"`
	Findings             []platformv1beta1.EfficiencyFinding `json:"findings,omitempty"`
}

// handleEfficiency lists the EfficiencyReports the caller may read, the largest savings first.
func (s *Server) handleEfficiency(w http.ResponseWriter, r *http.Request, c *caller) {
	reports, err := listAs(r.Context(), s, c, r.URL.Query().Get("namespace"),
		func(l *platformv1beta1.EfficiencyReportList) []platformv1beta1.EfficiencyReport { return l.Items })
	if err != nil {
		writeFailure(w, err)
		return
	}
	members, err := s.members(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]EfficiencySummary, 0, len(reports))
	for i := range reports {
		report := &reports[i]
		sum := EfficiencySummary{
			Namespace: report.Namespace, Name: report.Name, Target: report.Spec.TargetRef, Cluster: report.Spec.Cluster,
			CostSource: report.Status.CostSource, MonthlyCost: report.Status.MonthlyCost, CostPerMillionTokens: report.Status.CostPerMillionTokens,
			MonthlySavings: report.Status.MonthlySavings, Findings: report.Status.Findings,
		}
		if member := memberOf(members, report); member != nil {
			sum.Cluster, sum.Operator = member.Name, member.Spec.Operator
		}
		if cond := meta.FindStatusCondition(report.Status.Conditions, platformv1beta1.ConditionEvaluated); cond != nil {
			if sum.Evaluated = cond.Status == metav1.ConditionTrue; !sum.Evaluated {
				sum.Reason = cond.Reason
			}
		}
		out = append(out, sum)
	}
	slices.SortFunc(out, func(a, b EfficiencySummary) int {
		return cmp.Or(compareSavings(b.MonthlySavings, a.MonthlySavings), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	writeJSON(w, map[string]any{"reports": out})
}

// compareSavings orders an unknown saving below every known one.
func compareSavings(a, b *resource.Quantity) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return a.Cmp(*b)
}

// members lists the fleet's clusters, whatever the caller may read: their names are the hub's to give.
func (s *Server) members(ctx context.Context) ([]platformv1beta1.FleetCluster, error) {
	operator, err := client.New(s.Config, client.Options{Scheme: s.Scheme, Mapper: s.Mapper})
	if err != nil {
		return nil, err
	}
	var clusters platformv1beta1.FleetClusterList
	if err := operator.List(ctx, &clusters); err != nil {
		return nil, err
	}
	return clusters.Items, nil
}

// memberOf is the cluster report comes from, nil for the hub's own. An OCM member writes into its own
// namespace, whatever else it says; the hub itself writes a Karmada member's, beside the agent.
func memberOf(members []platformv1beta1.FleetCluster, report *platformv1beta1.EfficiencyReport) *platformv1beta1.FleetCluster {
	var named *platformv1beta1.FleetCluster
	for i := range members {
		switch backend, name := members[i].Spec.Backend.Name(); {
		case backend == "ocm" && name == report.Namespace:
			return &members[i]
		case backend == "karmada" && members[i].Name == report.Spec.Cluster:
			named = &members[i]
		}
	}
	return named
}
