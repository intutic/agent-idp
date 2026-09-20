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

package v1alpha1

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// nolint:unused
var approvalrequestlog = logf.Log.WithName("approvalrequest-resource")

// SetupApprovalRequestStatusWebhookWithManager registers the ApprovalRequest STATUS
// subresource validator in the manager. Unlike every other webhook in this package,
// ApprovalRequest's own MAIN-resource create/update needs no Go webhook at all — its full
// immutability (policyRef/agentRef/subject/expiresAt never change after creation) is
// already enforced by the CRD schema's own `self == oldSelf` XValidation rule (see
// api/v1alpha1/approvalrequest_types.go). This webhook exists purely for the one thing CEL
// genuinely cannot see: the admission request's own authenticated UserInfo, needed to pin
// decision.by and stop an approver from impersonating another identity.
func SetupApprovalRequestStatusWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1alpha1.ApprovalRequest{}).
		WithValidator(&ApprovalRequestStatusValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1alpha1-approvalrequest,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=approvalrequests/status,verbs=update,versions=v1alpha1,name=vapprovalrequest-status-v1alpha1.kb.io,admissionReviewVersions=v1

// ApprovalRequestStatusValidator is M18/D15's Kargo-style approval gate: the ONLY way an
// ApprovalRequest's status ever legitimately changes is (a) a human approver's RBAC-gated
// `PATCH .../status` appending exactly one ApprovalDecision (the "agentidp-approver" Role,
// see charts/agent-idp/templates/operator/rbac.yaml, grants `update` on
// approvalrequests/status and NOTHING else — no access to the main resource, no delete), or
// (b) ApprovalRequestReconciler's own phase recompute once decisions cross
// spec-resolved-policy's minApprovals. This validator tells those two cases apart
// STRUCTURALLY, by what each write actually touches, rather than by checking the caller's
// identity against a hardcoded controller ServiceAccount name — deliberately, since a
// hardcoded identity would be both fragile (drifts from the chart's real ServiceAccount
// name silently) and untestable under envtest (whose client authenticates as a fixed
// test-admin identity, never a real ServiceAccount). A decision-appending write must never
// also change phase, and a phase-changing write must never also touch decisions — every
// legitimate write is cleanly one or the other, so this single structural rule enforces
// "approvers never write phase" for free, without needing to know who the caller is.
type ApprovalRequestStatusValidator struct{}

// ValidateCreate implements webhook.CustomValidator. Live traffic never reaches this: the
// ValidatingWebhookConfiguration this type's marker generates scopes to
// resources=approvalrequests/status,verbs=update only — a CREATE always targets the main
// resource, which this webhook was never registered against. Implemented only to satisfy
// the CustomValidator interface.
func (v *ApprovalRequestStatusValidator) ValidateCreate(_ context.Context, _ *platformv1alpha1.ApprovalRequest) (admission.Warnings, error) {
	return nil, nil
}

// ValidateUpdate implements webhook.CustomValidator, enforcing the status-subresource rules
// described on ApprovalRequestStatusValidator's own doc.
func (v *ApprovalRequestStatusValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *platformv1alpha1.ApprovalRequest) (admission.Warnings, error) {
	phaseChanged := newObj.Status.Phase != oldObj.Status.Phase
	decisionsGrew := len(newObj.Status.Decisions) - len(oldObj.Status.Decisions)

	if phaseChanged {
		// A controller-style phase recompute. decisions must be byte-for-byte the slice the
		// controller itself just observed when it decided the new phase — bundling a phase
		// change with a decisions change in one request is exactly the "approver writes
		// phase" shape this webhook exists to deny.
		if decisionsGrew != 0 {
			return nil, denyf("a status update may not change phase and add a decision in the same request — " +
				"approvers append decisions only, the controller alone recomputes phase")
		}
		return nil, nil
	}

	if decisionsGrew < 0 {
		return nil, denyf("status.decisions is append-only — this update would remove %d entries", -decisionsGrew)
	}
	if decisionsGrew > 1 {
		return nil, denyf("status.decisions may only grow by exactly one entry per request, got a delta of %d", decisionsGrew)
	}

	// "no verdict changes": every existing decision must survive byte-for-byte, whether
	// this request grows the list by one or leaves its length unchanged — a same-length
	// update that mutates an EXISTING entry in place (e.g. flipping index 0's verdict)
	// would sail through a length-only check, so this compares content, not just count.
	for i := range oldObj.Status.Decisions {
		if newObj.Status.Decisions[i] != oldObj.Status.Decisions[i] {
			return nil, denyf("existing status.decisions entries are immutable")
		}
	}

	if decisionsGrew == 0 {
		// A genuine no-op with respect to decisions/phase (e.g. only conditions changed) —
		// the controller's own bookkeeping writes take this shape too.
		return nil, nil
	}

	// "Pending-only": an empty phase (the brief window between object creation and the
	// controller's own first reconcile, which sets it to Pending) is treated the same as
	// Pending — fail OPEN toward accepting a legitimate early approval race, not toward
	// blocking it just because the controller hasn't ticked yet. Any other, genuinely
	// terminal phase (Approved/Denied/Expired) rejects outright — "decision on terminal
	// request denied".
	if oldObj.Status.Phase != "" && oldObj.Status.Phase != platformv1alpha1.ApprovalPhasePending {
		return nil, denyf("ApprovalRequest %q is already %s — no further decisions accepted", oldObj.Name, oldObj.Status.Phase)
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, denyf("reading admission request: %v", err)
	}
	newDecision := newObj.Status.Decisions[len(newObj.Status.Decisions)-1]
	if newDecision.By != req.UserInfo.Username {
		return nil, denyf("status.decisions[].by (%q) must match the authenticated user (%q) — impersonation is denied",
			newDecision.By, req.UserInfo.Username)
	}
	return nil, nil
}

// ValidateDelete implements webhook.CustomValidator. Never reached live, for the same
// reason ValidateCreate isn't (see that method's doc) — DELETE has no meaning on a status
// subresource.
func (v *ApprovalRequestStatusValidator) ValidateDelete(_ context.Context, _ *platformv1alpha1.ApprovalRequest) (admission.Warnings, error) {
	return nil, nil
}
