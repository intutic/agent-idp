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
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// MemberUsageSink is the part of the usage store the hub writes member-reported usage to.
type MemberUsageSink interface {
	UpsertMemberReport(ctx context.Context, r metering.MemberReport, now time.Time) (int, error)
}

// boundUsage keeps at most MaxReportedUsage entries of a member's report, the CRD's own bound,
// for a member whose status (Karmada) the schema does not bound on the hub's side.
func boundUsage(usage []platformv1beta1.ReportedUsage) []platformv1beta1.ReportedUsage {
	if len(usage) > platformv1beta1.MaxReportedUsage {
		return usage[:platformv1beta1.MaxReportedUsage]
	}
	return usage
}

// storeMemberUsage records what cluster (run by operator) reports of ma's usage there. The
// store accepts only believable hours (metering.HourlyTotal.Accept). A metering failure is
// logged, never fatal: placement does not wait on the usage store.
func (r *ManagedAgentReconciler) storeMemberUsage(ctx context.Context, ma *platformv1beta1.ManagedAgent, cluster, operator string,
	usage []platformv1beta1.ReportedUsage) {
	if r.MemberUsage == nil || cluster == "" || len(usage) == 0 {
		return
	}
	report := metering.MemberReport{Cluster: cluster, Operator: operator, Tenant: ma.Spec.TenantRef, Agent: litellm.KeyAlias(ma.Namespace, ma.Name)}
	for _, u := range usage {
		report.Hours = append(report.Hours, metering.HourlyTotal{Start: u.BucketStart.UTC(), Meter: metering.Meter(u.Meter), Value: u.Value.AsApproximateFloat64()})
	}
	if _, err := r.MemberUsage.UpsertMemberReport(ctx, report, time.Now()); err != nil {
		logf.FromContext(ctx).Error(err, "storing member-reported usage", "cluster", cluster)
	}
}

// flushReportUsage stores a PlacedAgentReport's usage before the report is withdrawn, under the
// FleetCluster that names the report's OCM cluster.
func (r *ManagedAgentReconciler) flushReportUsage(ctx context.Context, ma *platformv1beta1.ManagedAgent, report *platformv1beta1.PlacedAgentReport) error {
	if r.MemberUsage == nil || report.Spec.AgentNamespace != ma.Namespace || report.Spec.AgentName != ma.Name || len(report.Spec.Usage) == 0 {
		return nil
	}
	members := &platformv1beta1.FleetClusterList{}
	if err := r.List(ctx, members); err != nil {
		return fmt.Errorf("listing FleetClusters: %w", err)
	}
	for i := range members.Items {
		if backend, cluster := members.Items[i].Spec.Backend.Name(); backend == "ocm" && cluster == report.Namespace {
			r.storeMemberUsage(ctx, ma, members.Items[i].Name, members.Items[i].Spec.Operator, boundUsage(report.Spec.Usage))
			return nil
		}
	}
	return nil
}
