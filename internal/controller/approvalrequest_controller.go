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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// conditionApprovalDecided is this controller's one condition, mirroring status.phase in
// the shared Conditions taxonomy (see api/v1alpha1/common_types.go's convention of every
// controller surfacing state both ways) — True once phase is terminal
// (Approved/Denied/Expired), False while still Pending.
const conditionApprovalDecided = "Decided"

// approvalRequestDefaultMinApprovals is the fallback used when spec.policyRef no longer
// resolves (the ApprovalPolicy that created this request was deleted after the fact) — an
// in-flight ApprovalRequest is not invalidated by its policy disappearing, but the fallback
// is deliberately the SAFEST value (require at least one real approval), never zero.
const approvalRequestDefaultMinApprovals = 1

// ApprovalRequestReconciler computes an ApprovalRequest's status.phase from its
// status.decisions against the resolved ApprovalPolicy's minApprovals — the ONLY writer of
// phase (see internal/webhook/v1alpha1's status-subresource validator, which structurally
// denies any status update from an approver that also touches phase). A single Deny decides
// the request immediately (Denied) — this milestone does not implement quorum-style "N
// denies required," matching how most human-approval systems treat one denial as
// sufficient to reject. Expiry is scheduled precisely via RequeueAfter at spec.expiresAt,
// not a periodic poll — every other state change (a new decision) already triggers a fresh
// reconcile for free, since a decision-append is itself a watched update to this object's
// own status.
type ApprovalRequestReconciler struct {
	client.Client
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalrequests,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalrequests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *ApprovalRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ar := &platformv1alpha1.ApprovalRequest{}
	if err := r.Get(ctx, req.NamespacedName, ar); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if isTerminalPhase(ar.Status.Phase) {
		return ctrl.Result{}, nil
	}

	wasEmpty := ar.Status.Phase == ""
	minApprovals := r.resolveMinApprovals(ctx, ar)

	newPhase, requeueAfter := decidePhase(ar, minApprovals, time.Now())
	if newPhase == ar.Status.Phase && !wasEmpty {
		// Nothing changed (still Pending, not yet expired) — just (re)schedule the exact
		// expiry requeue, no status write needed.
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	ar.Status.Phase = newPhase
	reason, message := phaseConditionReason(newPhase, len(approveDecisions(ar)), minApprovals)
	status := metav1.ConditionFalse
	if isTerminalPhase(newPhase) {
		status = metav1.ConditionTrue
	}
	setCondition(&ar.Status.Conditions, ar.Generation, conditionApprovalDecided, status, reason, message)

	if err := r.Status().Update(ctx, ar); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	r.recordPhaseEvent(ar, wasEmpty, newPhase)

	if isTerminalPhase(newPhase) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// resolveMinApprovals fetches spec.policyRef's own minApprovals, falling back to
// approvalRequestDefaultMinApprovals when the policy no longer exists or the field is
// unset (matching TelemetryReconciler's own "a dangling ref must fail open to a SAFE
// value, never a zero-valued struct" precedent — see that type's PolicyNotFound doc).
func (r *ApprovalRequestReconciler) resolveMinApprovals(ctx context.Context, ar *platformv1alpha1.ApprovalRequest) int32 {
	policy := &platformv1alpha1.ApprovalPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ar.Namespace, Name: ar.Spec.PolicyRef}, policy); err != nil {
		return approvalRequestDefaultMinApprovals
	}
	if policy.Spec.MinApprovals == nil {
		return approvalRequestDefaultMinApprovals
	}
	return *policy.Spec.MinApprovals
}

// decidePhase is the pure decision function: given the current decisions, the resolved
// minApprovals, and "now", what phase should this request be in, and — if still
// Pending — how long until it must be re-evaluated (exactly when it expires, never sooner).
// Extracted from Reconcile so the exact same logic is unit-testable without envtest.
func decidePhase(ar *platformv1alpha1.ApprovalRequest, minApprovals int32, now time.Time) (phase string, requeueAfter time.Duration) {
	if len(denyDecisions(ar)) > 0 {
		return platformv1alpha1.ApprovalPhaseDenied, 0
	}
	if int32(len(approveDecisions(ar))) >= minApprovals {
		return platformv1alpha1.ApprovalPhaseApproved, 0
	}
	if until := ar.Spec.ExpiresAt.Time.Sub(now); until > 0 {
		return platformv1alpha1.ApprovalPhasePending, until
	}
	return platformv1alpha1.ApprovalPhaseExpired, 0
}

func approveDecisions(ar *platformv1alpha1.ApprovalRequest) []platformv1alpha1.ApprovalDecision {
	return decisionsWithVerdict(ar, "Approve")
}

func denyDecisions(ar *platformv1alpha1.ApprovalRequest) []platformv1alpha1.ApprovalDecision {
	return decisionsWithVerdict(ar, "Deny")
}

func decisionsWithVerdict(ar *platformv1alpha1.ApprovalRequest, verdict string) []platformv1alpha1.ApprovalDecision {
	var out []platformv1alpha1.ApprovalDecision
	for _, d := range ar.Status.Decisions {
		if d.Verdict == verdict {
			out = append(out, d)
		}
	}
	return out
}

func isTerminalPhase(phase string) bool {
	return phase == platformv1alpha1.ApprovalPhaseApproved ||
		phase == platformv1alpha1.ApprovalPhaseDenied ||
		phase == platformv1alpha1.ApprovalPhaseExpired
}

func phaseConditionReason(phase string, approvals int, minApprovals int32) (reason, message string) {
	switch phase {
	case platformv1alpha1.ApprovalPhaseApproved:
		return "MinApprovalsMet", fmt.Sprintf("received %d/%d required approvals", approvals, minApprovals)
	case platformv1alpha1.ApprovalPhaseDenied:
		return "Denied", "a decision denied this request"
	case platformv1alpha1.ApprovalPhaseExpired:
		return "TTLExceeded", fmt.Sprintf("expired with %d/%d required approvals", approvals, minApprovals)
	default:
		return "AwaitingApprovals", fmt.Sprintf("%d/%d required approvals so far", approvals, minApprovals)
	}
}

// recordPhaseEvent emits the audit-trail K8s Event for a phase transition — "ApprovalRequested"
// on the very first reconcile (the operator's /v1/approvals endpoint already created the
// object; this is this controller's own first observation of it), and
// "Granted"/"Denied"/"Expired" on the corresponding terminal transitions. Alongside
// status.conditions, this is the "Audit = conditions + K8s Events" pairing the plan calls
// for (a guardian/gateway-side OTel span per verdict is that audit trail's other half — see
// M18.6/M18.7).
func (r *ApprovalRequestReconciler) recordPhaseEvent(ar *platformv1alpha1.ApprovalRequest, wasEmpty bool, newPhase string) {
	if r.Recorder == nil {
		return
	}
	if wasEmpty {
		r.Recorder.Eventf(ar, corev1.EventTypeNormal, "ApprovalRequested", "awaiting approval for %s %s", ar.Spec.Subject.Kind, ar.Spec.Subject.Tool)
	}
	switch newPhase {
	case platformv1alpha1.ApprovalPhaseApproved:
		r.Recorder.Event(ar, corev1.EventTypeNormal, "Granted", "approved")
	case platformv1alpha1.ApprovalPhaseDenied:
		r.Recorder.Event(ar, corev1.EventTypeWarning, "Denied", "denied")
	case platformv1alpha1.ApprovalPhaseExpired:
		r.Recorder.Event(ar, corev1.EventTypeWarning, "Expired", "expired before receiving the required approvals")
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ApprovalRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ApprovalRequest{}).
		Named("approvalrequest").
		Complete(r)
}
