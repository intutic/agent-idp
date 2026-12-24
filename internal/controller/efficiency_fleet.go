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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// MirrorEfficiencyReports makes this cluster's namespace on the hub hold a copy of each of reports, and
// of no other. Until the cluster is registered with a hub there is nowhere to copy them to.
func (r *FleetReporterReconciler) MirrorEfficiencyReports(ctx context.Context, reports []platformv1beta1.EfficiencyReport) error {
	hub, cluster, err := r.hubClient(ctx)
	if err != nil || hub == nil {
		return err
	}
	var list platformv1beta1.EfficiencyReportList
	if err := hub.List(ctx, &list, client.InNamespace(cluster)); err != nil {
		return fmt.Errorf("listing this cluster's EfficiencyReports on the hub: %w", err)
	}

	names := hubReportNames(reports)
	targets := make(map[string]platformv1beta1.EfficiencyTargetRef, len(reports))
	for i, name := range names {
		targets[name] = reports[i].Spec.TargetRef
	}
	stored := make(map[string]*platformv1beta1.EfficiencyReport, len(list.Items))
	for i := range list.Items {
		old := &list.Items[i]
		if old.Spec.Cluster != cluster {
			continue // the hub's own
		}
		// A target cannot be changed, so a copy whose name now means another target goes too.
		if target, ok := targets[old.Name]; ok && target == old.Spec.TargetRef {
			stored[old.Name] = old
		} else if err := hub.Delete(ctx, old); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("removing EfficiencyReport %s from the hub: %w", old.Name, err)
		}
	}

	var refused []error
	for i, name := range names {
		blank := &platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{Namespace: cluster, Name: name, Labels: map[string]string{
				platformv1beta1.LabelOwnerKind: reports[i].Labels[platformv1beta1.LabelOwnerKind],
				platformv1beta1.LabelOwnerName: reports[i].Labels[platformv1beta1.LabelOwnerName]}},
			Spec: platformv1beta1.EfficiencyReportSpec{TargetRef: reports[i].Spec.TargetRef, Cluster: cluster}}
		if err := copyReport(ctx, hub, stored[name], blank, &reports[i].Status); err != nil {
			err = fmt.Errorf("copying EfficiencyReport %s to the hub: %w", name, err)
			if status := apierrors.APIStatus(nil); !errors.As(err, &status) {
				return errors.Join(append(refused, err)...) // the hub is away: the rest would fail as well
			}
			refused = append(refused, err)
		}
	}
	return errors.Join(refused...)
}

// storeMemberEfficiency keeps, beside ma, a report for each cluster whose copy of it says how that
// cluster judged it, and no other of ma's own.
func (r *ManagedAgentReconciler) storeMemberEfficiency(ctx context.Context, ma *platformv1beta1.ManagedAgent,
	judged map[string]*platformv1beta1.EfficiencyReportStatus) error {
	var list platformv1beta1.EfficiencyReportList
	if err := r.List(ctx, &list, client.InNamespace(ma.Namespace)); err != nil {
		return fmt.Errorf("listing the agent's EfficiencyReports: %w", err)
	}
	var errs []error
	stored := map[string]*platformv1beta1.EfficiencyReport{}
	for i := range list.Items {
		old := &list.Items[i]
		switch {
		case old.Spec.Cluster == "" || !metav1.IsControlledBy(old, ma):
			// this cluster's own, or one an OCM member wrote into a namespace of the same name
		case judged[old.Spec.Cluster] != nil:
			stored[old.Spec.Cluster] = old
		default:
			errs = append(errs, client.IgnoreNotFound(r.Delete(ctx, old)))
		}
	}
	for cluster, status := range judged {
		if status == nil || cluster == "" { // without a cluster it would pass for this one's own
			continue
		}
		blank := &platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{Namespace: ma.Namespace, Name: "managedagent-" + ma.Name + "." + cluster, Labels: map[string]string{
				platformv1beta1.LabelOwnerKind: "ManagedAgent", platformv1beta1.LabelOwnerName: ma.Name}},
			Spec: platformv1beta1.EfficiencyReportSpec{Cluster: cluster,
				TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ma.Namespace, Name: ma.Name}}}
		if err := controllerutil.SetControllerReference(ma, blank, r.Scheme); err != nil {
			return err
		}
		if err := copyReport(ctx, r.Client, stored[cluster], blank, status); err != nil {
			errs = append(errs, fmt.Errorf("copying what cluster %s says: %w", cluster, err))
		}
	}
	return errors.Join(errs...)
}

// copyReport brings stored, the hub's copy of a member's report, to what said is; nil when there is
// none yet, and blank is then created.
func copyReport(ctx context.Context, hub client.Client, stored, blank *platformv1beta1.EfficiencyReport, said *platformv1beta1.EfficiencyReportStatus) error {
	if stored == nil {
		stored = blank
		if err := hub.Create(ctx, stored); err != nil {
			return err
		}
	}
	status := said.DeepCopy()
	status.Candidates = nil
	if equality.Semantic.DeepEqual(&stored.Status, status) {
		return nil
	}
	stored.Status = *status
	return hub.Status().Update(ctx, stored)
}

// hubReportNames names the hub's copy of each report after its target. Names that would be too long,
// or the same for two targets (a/b-c and a-b/c), get a hash of the target.
func hubReportNames(reports []platformv1beta1.EfficiencyReport) []string {
	names := make([]string, len(reports))
	uses := map[string]int{}
	for i := range reports {
		t := reports[i].Spec.TargetRef
		names[i] = strings.ToLower(t.Kind) + "-" + t.Name
		if t.Namespace != "" {
			names[i] = strings.ToLower(t.Kind) + "-" + t.Namespace + "-" + t.Name
		}
		uses[names[i]]++
	}
	for i, name := range names {
		if len(name) <= 253 && uses[name] == 1 {
			continue
		}
		t := reports[i].Spec.TargetRef
		sum := sha256.Sum256([]byte(t.Kind + "/" + t.Namespace + "/" + t.Name))
		names[i] = strings.TrimRight(name[:min(len(name), 236)], "-.") + "-" + hex.EncodeToString(sum[:])[:16]
	}
	return names
}
