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

// Package subreconcilers holds the SubReconciler interface and its model/harness/sandbox/
// guardrail/network/telemetry implementations. The ManagedAgent top-level reconciler
// (internal/controller/managedagent_controller.go) fans out to every registered
// SubReconciler on each pass, in the fixed order defined there, and folds each one's
// Outcome into the matching status condition.
//
// Every implementation here in M2 is a stub: it inspects whether its facet of
// ManagedAgent.spec is requested and reports NotRequested (True) or NotImplemented
// (Unknown) accordingly, never touching cluster state. Later milestones replace each stub
// with a real implementation (M4: model/harness via kagent; M5: sandbox/network; M6:
// guardrail) without changing this interface or the fan-out order.
package subreconcilers

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Outcome is the result of one SubReconciler pass, folded directly into the matching
// status condition by the caller. Status is Unknown/NotImplemented for a stub, True once a
// facet is either not requested or successfully reconciled, and False (with a non-nil
// error) when reconciliation was attempted and failed.
type Outcome struct {
	Status  metav1.ConditionStatus
	Reason  string
	Message string
	// RequeueAfter requests a delayed requeue when non-zero (e.g. waiting on a
	// ModelArtifact to become Verified before a ModelPool can be created).
	RequeueAfter time.Duration
}

// NotRequested is the Outcome reported when a facet of ManagedAgent.spec is simply not
// requested (e.g. sandbox.enabled is false) — this is a success state, not a gap.
func NotRequested(reason string) Outcome {
	return Outcome{Status: metav1.ConditionTrue, Reason: reason}
}

// NotImplemented is the Outcome reported by an M2 stub when its facet IS requested but no
// real implementation exists yet. Unknown (not False) because this is a build gap, not a
// reconcile failure — the aggregate Ready condition will not go True, but the ManagedAgent
// will not be reported Failed either.
func NotImplemented(reason string) Outcome {
	return Outcome{Status: metav1.ConditionUnknown, Reason: reason, Message: "not implemented yet"}
}

// Reconciled is the Outcome reported on successful reconciliation of a requested facet.
func Reconciled(reason string) Outcome {
	return Outcome{Status: metav1.ConditionTrue, Reason: reason}
}

// SubReconciler drives one facet of a ManagedAgent's desired state (model, harness,
// sandbox, guardrail, network, telemetry) toward reality.
type SubReconciler interface {
	// Name identifies this sub-reconciler for logging/metrics.
	Name() string

	// ConditionType is the status condition type this sub-reconciler reports — one of
	// the Condition* constants in api/v1alpha1/common_types.go.
	ConditionType() string

	// Reconcile drives this facet toward the desired state described by ma. A non-nil
	// error means an attempted reconciliation failed (folds into ConditionFalse/
	// ReconcileError); Outcome communicates every other terminal state.
	Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (Outcome, error)

	// Teardown removes any resources this sub-reconciler owns for ma. Idempotent: called
	// repeatedly during ManagedAgent deletion until it returns nil.
	Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error
}
