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
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// nolint:unused
// log is for logging in this package.
var telemetrypolicylog = logf.Log.WithName("telemetrypolicy-resource")

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies,verbs=get;list;watch

// SetupTelemetryPolicyWebhookWithManager registers the webhook for TelemetryPolicy in the manager.
func SetupTelemetryPolicyWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1alpha1.TelemetryPolicy{}).
		WithValidator(&TelemetryPolicyCustomValidator{Client: mgr.GetClient()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1alpha1-telemetrypolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=telemetrypolicies,verbs=create;update,versions=v1alpha1,name=vtelemetrypolicy-v1alpha1.kb.io,admissionReviewVersions=v1

// TelemetryPolicyCustomValidator enforces the one cross-object rule the CRD schema's own
// XValidation markers cannot express: at most one TelemetryPolicy per namespace may set
// spec.default=true (CEL rules only ever see one object at a time — this genuinely needs a
// List of siblings, the same shape internal/webhook/v1alpha1/managedagent_webhook.go's
// Workspace-inference defaulter already uses for a different cross-object lookup).
type TelemetryPolicyCustomValidator struct {
	Client client.Client
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1alpha1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon creation", "name", obj.GetName())
	return nil, v.validateSingleDefault(ctx, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *platformv1alpha1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon update", "name", newObj.GetName())
	return nil, v.validateSingleDefault(ctx, newObj)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateDelete(_ context.Context, obj *platformv1alpha1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon deletion", "name", obj.GetName())
	return nil, nil
}

// validateSingleDefault denies obj when it sets spec.default=true and a DIFFERENT
// TelemetryPolicy in the same namespace already does too — an update that leaves its own
// already-true default unchanged must not self-conflict, hence the name exclusion below
// rather than a bare "any default exists" count.
func (v *TelemetryPolicyCustomValidator) validateSingleDefault(ctx context.Context, obj *platformv1alpha1.TelemetryPolicy) error {
	if !obj.Spec.Default {
		return nil
	}
	var siblings platformv1alpha1.TelemetryPolicyList
	if err := v.Client.List(ctx, &siblings, client.InNamespace(obj.GetNamespace())); err != nil {
		return denyf("listing TelemetryPolicies in namespace %q: %v", obj.GetNamespace(), err)
	}
	for _, sibling := range siblings.Items {
		if sibling.Name == obj.GetName() {
			continue
		}
		if sibling.Spec.Default {
			return denyf("namespace %q already has a default TelemetryPolicy (%q) — at most one is allowed", obj.GetNamespace(), sibling.Name)
		}
	}
	return nil
}
