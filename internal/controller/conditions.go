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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// setCondition sets the named condition to the given status/reason/message on conditions,
// always stamping ObservedGeneration. This is the single call site every sub-reconciler and
// top-level reconciler uses to report state, matching the conditions taxonomy in
// api/v1beta1/common_types.go.
func setCondition(conditions *[]metav1.Condition, generation int64, condType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
}

// conditionTrue reports whether the named condition is currently True.
func conditionTrue(conditions []metav1.Condition, condType string) bool {
	return meta.IsStatusConditionTrue(conditions, condType)
}

// conditionStatus returns the current status of the named condition, or empty if absent.
// conditionReason returns condType's reason, or "" when the condition is absent.
func conditionReason(conditions []metav1.Condition, condType string) string {
	if c := meta.FindStatusCondition(conditions, condType); c != nil {
		return c.Reason
	}
	return ""
}

// runFinished reports whether conditions record that the object's pipeline run for generation
// ended: condType was set at that generation with one of reasons. A reconciler that finds no
// run checks it before submitting, because Argo prunes finished Workflows (retentionPolicy) and
// a pruned run must not be submitted again.
func runFinished(conditions []metav1.Condition, condType string, generation int64, reasons ...string) bool {
	c := meta.FindStatusCondition(conditions, condType)
	return c != nil && c.ObservedGeneration == generation && slices.Contains(reasons, c.Reason)
}

func conditionStatus(conditions []metav1.Condition, condType string) metav1.ConditionStatus {
	c := meta.FindStatusCondition(conditions, condType)
	if c == nil {
		return ""
	}
	return c.Status
}
