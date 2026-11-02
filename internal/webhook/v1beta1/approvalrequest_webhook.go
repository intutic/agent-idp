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

package v1beta1

import (
	"context"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// nolint:unused
var approvalrequestlog = logf.Log.WithName("approvalrequest-resource")

// SetupApprovalRequestStatusWebhookWithManager registers the ApprovalRequest STATUS
// subresource validator in the manager. Unlike every other webhook in this package,
// ApprovalRequest's own MAIN-resource create/update needs no Go webhook at all — its full
// immutability (policyRef/agentRef/subject/expiresAt never change after creation) is
// already enforced by the CRD schema's own `self == oldSelf` XValidation rule (see
// api/v1beta1/approvalrequest_types.go). This webhook exists purely for the one thing CEL
// genuinely cannot see: the admission request's own authenticated UserInfo, needed to pin
// decision.by and stop an approver from impersonating another identity.
//
// delegate, when set, is the one identity that may record a decision for someone else: the
// gateway's ext-proc, for a service account that sent its verdict on the task waiting for it
// (internal/controller.GatewayExtProcApprovalDecider). Such a decision is accepted only for a
// service account that Kubernetes itself lets update approvalrequests/status there.
func SetupApprovalRequestStatusWebhookWithManager(mgr ctrl.Manager, delegate string) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.ApprovalRequest{}).
		WithValidator(&ApprovalRequestStatusValidator{Delegate: delegate, Reviews: mgr.GetClient()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-approvalrequest,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=approvalrequests/status,verbs=update,versions=v1beta1,name=vapprovalrequest-status-v1beta1.kb.io,admissionReviewVersions=v1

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
type ApprovalRequestStatusValidator struct {
	// Delegate may record a service account's decision for it (SetupApprovalRequestStatusWebhookWithManager).
	Delegate string
	// Reviews creates the SubjectAccessReviews a delegated decision is checked with.
	Reviews client.Client
}

// ValidateCreate implements webhook.CustomValidator. Live traffic never reaches this: the
// ValidatingWebhookConfiguration this type's marker generates scopes to
// resources=approvalrequests/status,verbs=update only — a CREATE always targets the main
// resource, which this webhook was never registered against. Implemented only to satisfy
// the CustomValidator interface.
func (v *ApprovalRequestStatusValidator) ValidateCreate(_ context.Context, _ *platformv1beta1.ApprovalRequest) (admission.Warnings, error) {
	return nil, nil
}

// ValidateUpdate implements webhook.CustomValidator, enforcing the status-subresource rules
// described on ApprovalRequestStatusValidator's own doc.
func (v *ApprovalRequestStatusValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *platformv1beta1.ApprovalRequest) (admission.Warnings, error) {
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
	if oldObj.Status.Phase != "" && oldObj.Status.Phase != platformv1beta1.ApprovalPhasePending {
		return nil, denyf("ApprovalRequest %q is already %s — no further decisions accepted", oldObj.Name, oldObj.Status.Phase)
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, denyf("reading admission request: %v", err)
	}
	newDecision := newObj.Status.Decisions[len(newObj.Status.Decisions)-1]
	if newDecision.By != req.UserInfo.Username {
		if ok, err := v.delegated(ctx, req.UserInfo.Username, newObj, newDecision.By); err != nil || !ok {
			return nil, denyf("status.decisions[].by (%q) must match the authenticated user (%q) — impersonation is denied",
				newDecision.By, req.UserInfo.Username)
		}
	}
	return nil, nil
}

// delegated reports a decision the delegate recorded for a service account that may decide
// approvals in ar's namespace itself.
func (v *ApprovalRequestStatusValidator) delegated(ctx context.Context, requester string, ar *platformv1beta1.ApprovalRequest, by string) (bool, error) {
	const saPrefix = "system:serviceaccount:"
	// externalPrefix repeats internal/controller.ExternalApproverPrefix: a service account of a trusted
	// issuer other than this cluster's, which the ext-proc recorded as "oidc:<subject>" with no groups.
	const externalPrefix = "oidc:"
	if v.Delegate == "" || requester != v.Delegate || v.Reviews == nil {
		return false, nil
	}
	var groups []string
	switch {
	case strings.HasPrefix(by, saPrefix):
		saNamespace, _, _ := strings.Cut(strings.TrimPrefix(by, saPrefix), ":")
		groups = []string{"system:serviceaccounts", "system:serviceaccounts:" + saNamespace, "system:authenticated"}
	case strings.HasPrefix(by, externalPrefix+saPrefix):
		groups = []string{"system:authenticated"}
	default:
		return false, nil
	}
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   by,
		Groups: groups,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ar.Namespace, Verb: "update", Group: platformv1beta1.GroupVersion.Group,
			Resource: "approvalrequests", Subresource: "status", Name: ar.Name,
		},
	}}
	if err := v.Reviews.Create(ctx, review); err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

// ValidateDelete implements webhook.CustomValidator. Never reached live, for the same
// reason ValidateCreate isn't (see that method's doc) — DELETE has no meaning on a status
// subresource.
func (v *ApprovalRequestStatusValidator) ValidateDelete(_ context.Context, _ *platformv1beta1.ApprovalRequest) (admission.Warnings, error) {
	return nil, nil
}
