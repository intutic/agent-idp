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
		if err := copyReport(ctx, hub, stored[name], client.ObjectKey{Namespace: cluster, Name: name}, &reports[i]); err != nil {
			err = fmt.Errorf("copying EfficiencyReport %s to the hub: %w", name, err)
			if status := apierrors.APIStatus(nil); !errors.As(err, &status) {
				return errors.Join(append(refused, err)...) // the hub is away: the rest would fail as well
			}
			refused = append(refused, err)
		}
	}
	return errors.Join(refused...)
}

// copyReport brings stored, the hub's copy at key, to what report says; nil when there is none yet.
func copyReport(ctx context.Context, hub client.Client, stored *platformv1beta1.EfficiencyReport, key client.ObjectKey,
	report *platformv1beta1.EfficiencyReport) error {
	if stored == nil {
		stored = &platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{
				platformv1beta1.LabelOwnerKind: report.Labels[platformv1beta1.LabelOwnerKind],
				platformv1beta1.LabelOwnerName: report.Labels[platformv1beta1.LabelOwnerName]}},
			Spec: platformv1beta1.EfficiencyReportSpec{TargetRef: report.Spec.TargetRef, Cluster: key.Namespace},
		}
		if err := hub.Create(ctx, stored); err != nil {
			return err
		}
	}
	status := report.Status.DeepCopy()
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
