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

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// nolint:unused
var memorybindinglog = logf.Log.WithName("memorybinding-resource")

// SetupMemoryBindingWebhookWithManager registers the webhook for MemoryBinding in the
// manager.
func SetupMemoryBindingWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.MemoryBinding{}).
		WithValidator(&MemoryBindingCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-memorybinding,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=memorybindings,verbs=create;update,versions=v1beta1,name=vmemorybinding-v1beta1.kb.io,admissionReviewVersions=v1

// MemoryBindingCustomValidator denies a binding whose resolved MemoryClass residency
// conflicts with its own namespace's Tenant residency (via the Workspace bound to that
// namespace) — the first in-repo READER of Tenant.spec.residency (M23 later adds the
// PLACEMENT-time enforcer; this is admission-time only). The MemoryBindingReconciler
// re-checks the identical condition on every reconcile (surfaced as
// Provisioned=False/ResidencyConflict) for a residency that only comes to conflict AFTER
// this binding already exists — a Tenant/Workspace/MemoryClass residency edit this webhook
// never sees.
type MemoryBindingCustomValidator struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
}

func (v *MemoryBindingCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.MemoryBinding) (admission.Warnings, error) {
	memorybindinglog.Info("Validation for MemoryBinding upon creation", "name", obj.GetName())
	return nil, v.validate(ctx, obj)
}

func (v *MemoryBindingCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *platformv1beta1.MemoryBinding) (admission.Warnings, error) {
	memorybindinglog.Info("Validation for MemoryBinding upon update", "name", newObj.GetName())
	return nil, v.validate(ctx, newObj)
}

func (v *MemoryBindingCustomValidator) ValidateDelete(_ context.Context, _ *platformv1beta1.MemoryBinding) (admission.Warnings, error) {
	return nil, nil
}

// validate is exempted for an object already mid-deletion, matching
// ManagedAgentCustomValidator.validate's identical, more-detailed precedent: finalizer
// removal is itself an Update, so denying it here over a residency conflict that appeared
// AFTER creation would strand the object in Terminating forever.
func (v *MemoryBindingCustomValidator) validate(ctx context.Context, mb *platformv1beta1.MemoryBinding) error {
	if !mb.GetDeletionTimestamp().IsZero() {
		return nil
	}

	class := &platformv1beta1.MemoryClass{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: mb.Spec.MemoryClassRef}, class); err != nil {
		return denyf("resolving memoryClassRef %q: %v", mb.Spec.MemoryClassRef, err)
	}
	if class.Spec.Residency == "" {
		return nil
	}

	var workspaces platformv1beta1.WorkspaceList
	if err := v.Client.List(ctx, &workspaces, client.InNamespace(mb.GetNamespace())); err != nil {
		return denyf("listing workspaces in namespace %q: %v", mb.GetNamespace(), err)
	}
	if len(workspaces.Items) != 1 || workspaces.Items[0].Spec.TenantRef == "" {
		// Ambiguous/missing Workspace binding — not this webhook's problem to solve,
		// matching ManagedAgentCustomDefaulter.inferTenantFromWorkspace's identical
		// precedent (Kyverno enforces at most one Workspace per namespace elsewhere).
		return nil
	}

	tenantRef := workspaces.Items[0].Spec.TenantRef
	tenant := &platformv1beta1.Tenant{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: tenantRef}, tenant); err != nil {
		// A dangling tenantRef is the Workspace's own problem, not this check's to
		// enforce against — mirrors the identical "resolve failure isn't this webhook's
		// job" posture just above.
		return nil
	}
	if tenant.Spec.Residency != "" && tenant.Spec.Residency != class.Spec.Residency {
		return denyf("tenant %q residency %q conflicts with MemoryClass %q residency %q",
			tenantRef, tenant.Spec.Residency, class.Name, class.Spec.Residency)
	}
	return nil
}
