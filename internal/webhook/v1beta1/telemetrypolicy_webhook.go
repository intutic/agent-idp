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
// log is for logging in this package.
var telemetrypolicylog = logf.Log.WithName("telemetrypolicy-resource")

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies,verbs=get;list;watch

// SetupTelemetryPolicyWebhookWithManager registers the webhook for TelemetryPolicy in the manager.
func SetupTelemetryPolicyWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.TelemetryPolicy{}).
		WithValidator(&TelemetryPolicyCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-telemetrypolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=telemetrypolicies,verbs=create;update,versions=v1beta1,name=vtelemetrypolicy-v1beta1.kb.io,admissionReviewVersions=v1

// TelemetryPolicyCustomValidator enforces the one cross-object rule the CRD schema's own
// XValidation markers cannot express: at most one TelemetryPolicy per namespace may set
// spec.default=true (CEL rules only ever see one object at a time — this genuinely needs a
// List of siblings, the same shape internal/webhook/v1beta1/managedagent_webhook.go's
// Workspace-inference defaulter already uses for a different cross-object lookup).
type TelemetryPolicyCustomValidator struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon creation", "name", obj.GetName())
	return samplingWarnings(obj), v.validateSingleDefault(ctx, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *platformv1beta1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon update", "name", newObj.GetName())
	return samplingWarnings(newObj), v.validateSingleDefault(ctx, newObj)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type TelemetryPolicy.
func (v *TelemetryPolicyCustomValidator) ValidateDelete(_ context.Context, obj *platformv1beta1.TelemetryPolicy) (admission.Warnings, error) {
	telemetrypolicylog.Info("Validation for TelemetryPolicy upon deletion", "name", obj.GetName())
	return nil, nil
}

// validateSingleDefault denies obj when it sets spec.default=true and a DIFFERENT
// TelemetryPolicy in the same namespace already does too — an update that leaves its own
// already-true default unchanged must not self-conflict, hence the name exclusion below
// rather than a bare "any default exists" count.
func (v *TelemetryPolicyCustomValidator) validateSingleDefault(ctx context.Context, obj *platformv1beta1.TelemetryPolicy) error {
	if !obj.Spec.Default {
		return nil
	}
	var siblings platformv1beta1.TelemetryPolicyList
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

// samplingWarnings tells the author when samplingPercent cannot do anything: sampling is
// applied at the collector to the export copy of an agent's spans only (see
// TelemetryPolicySpec's doc), so without export.target=OTLP the metering copy is unaffected
// and the field is inert. A warning, not a denial — the policy is valid, just incomplete.
func samplingWarnings(tp *platformv1beta1.TelemetryPolicy) admission.Warnings {
	if tp.Spec.SamplingPercent == nil || *tp.Spec.SamplingPercent == 100 {
		return nil
	}
	if tp.Spec.Export.Target == "OTLP" {
		return nil
	}
	return admission.Warnings{"spec.samplingPercent applies only to spans exported to an OTLP endpoint (spec.export.target: OTLP); " +
		"the metering copy that feeds usage_events is never sampled, so with export.target UsageIngest this value has no effect"}
}
