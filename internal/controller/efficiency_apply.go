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
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

const (
	// EventReasonEfficiencyApplied is the Event on a target whose finding was applied, and
	// EventReasonEfficiencyNotApplied when the API refused the change.
	EventReasonEfficiencyApplied    = "EfficiencyApplied"
	EventReasonEfficiencyNotApplied = "EfficiencyNotApplied"
	// efficiencyFieldManager owns what the evaluator applied to a target.
	efficiencyFieldManager = "agentidp-efficiency"
)

// appliedFindings are the findings that may be applied: they stop what nobody uses, and it starts
// again on the next request. What changes a workload's size is left to a person.
var appliedFindings = []platformv1beta1.EfficiencyFindingType{
	platformv1beta1.FindingIdlePool, platformv1beta1.FindingIdleWarmPool, platformv1beta1.FindingIdleSandboxTime,
}

// appliedFinding is the record of one, by type, in the target's AnnotationEfficiencyApplied.
type appliedFinding struct {
	Time metav1.Time     `json:"time"`
	Undo json.RawMessage `json:"undo"` // the merge patch that puts back what was there
}

// apply changes r's owner as this cycle's findings say, when the operator and the owner both ask for
// it. Each type is applied once: after that its record stands, so nothing fights a person, or a Git
// repository, that puts the old value back.
func (e *EfficiencyEvaluator) apply(ctx context.Context, s *evalSnapshot, r *targetResult) error {
	if !e.Settings.Apply || r.owner.GetAnnotations()[platformv1beta1.AnnotationEfficiency] != platformv1beta1.EfficiencyApply {
		return nil
	}
	if _, placed := r.owner.GetLabels()[platformv1beta1.LabelPlacedByHub]; placed {
		return nil // the hub's copy, which the hub would put back
	}
	applied := map[platformv1beta1.EfficiencyFindingType]appliedFinding{}
	if raw := r.owner.GetAnnotations()[platformv1beta1.AnnotationEfficiencyApplied]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &applied); err != nil {
			return fmt.Errorf("reading the annotation %s: %w", platformv1beta1.AnnotationEfficiencyApplied, err)
		}
	}
	for _, f := range r.findings {
		if _, done := applied[f.Type]; done || f.Patch == "" || f.Confidence == platformv1beta1.ConfidenceLow || !slices.Contains(appliedFindings, f.Type) {
			continue
		}
		var patch, object map[string]any
		if err := json.Unmarshal([]byte(f.Patch), &patch); err != nil {
			return fmt.Errorf("reading the patch of %s: %w", f.Type, err)
		}
		raw, err := json.Marshal(r.owner)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			return err
		}
		undo, err := json.Marshal(undoOf(patch, object))
		if err != nil {
			return err
		}
		applied[f.Type] = appliedFinding{Time: metav1.NewTime(s.now), Undo: undo}
		record, err := json.Marshal(applied)
		if err != nil {
			return err
		}
		// The version makes the API refuse a change to anything newer than what was judged.
		patch["metadata"] = map[string]any{"resourceVersion": r.owner.GetResourceVersion(),
			"annotations": map[string]any{platformv1beta1.AnnotationEfficiencyApplied: string(record)}}
		data, err := json.Marshal(patch)
		if err != nil {
			return err
		}
		err = e.Client.Patch(ctx, r.owner, client.RawPatch(types.MergePatchType, data), client.FieldOwner(efficiencyFieldManager))
		switch {
		case apierrors.IsConflict(err), apierrors.IsNotFound(err):
			return nil // judged again next cycle
		case apierrors.IsInvalid(err), apierrors.IsForbidden(err):
			e.Recorder.Eventf(r.owner, corev1.EventTypeWarning, EventReasonEfficiencyNotApplied, "Could not apply %s: %v", f.Type, err)
			return nil
		case err != nil:
			return fmt.Errorf("applying %s: %w", f.Type, err)
		}
		e.Recorder.Eventf(r.owner, corev1.EventTypeNormal, EventReasonEfficiencyApplied, "Applied %s: %s The annotation %s has the patch that undoes it",
			f.Type, f.Patch, platformv1beta1.AnnotationEfficiencyApplied)
	}
	return nil
}

// undoOf is the JSON merge patch that takes object, once patched, back to what it was.
func undoOf(patch, object map[string]any) map[string]any {
	undo := map[string]any{}
	for k, v := range patch {
		was, had := object[k]
		into, isMap := v.(map[string]any)
		from, wasMap := was.(map[string]any)
		switch {
		case !had:
			undo[k] = nil
		case isMap && wasMap:
			undo[k] = undoOf(into, from)
		default:
			undo[k] = was
		}
	}
	return undo
}
