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
	"github.com/intutic/agent-idp/pkg/providerrouter"
)

// nolint:unused
// log is for logging in this package.
var modelroutelog = logf.Log.WithName("modelroute-resource")

// SetupModelRouteWebhookWithManager registers the webhook for ModelRoute in the manager.
func SetupModelRouteWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.ModelRoute{}).
		WithValidator(&ModelRouteCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-modelroute,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=modelroutes,verbs=create;update,versions=v1beta1,name=vmodelroute-v1beta1.kb.io,admissionReviewVersions=v1

// ModelRouteCustomValidator enforces LLD §4's validateModelRoute: every entry in
// spec.preference must be permitted by the referenced ProviderPolicy. It calls the exact
// same providerrouter.Evaluate function the ManagedAgent webhook (indirectly, via
// modelRouteRef) and the M7 runtime router both call — the fail-closed admission check and
// the runtime re-check are one piece of logic, not two that could drift apart.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ModelRouteCustomValidator struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ModelRoute.
func (v *ModelRouteCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.ModelRoute) (admission.Warnings, error) {
	modelroutelog.Info("Validation for ModelRoute upon creation", "name", obj.GetName())
	return nil, v.validate(ctx, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ModelRoute.
func (v *ModelRouteCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *platformv1beta1.ModelRoute) (admission.Warnings, error) {
	modelroutelog.Info("Validation for ModelRoute upon update", "name", newObj.GetName())
	return nil, v.validate(ctx, newObj)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ModelRoute.
func (v *ModelRouteCustomValidator) ValidateDelete(_ context.Context, obj *platformv1beta1.ModelRoute) (admission.Warnings, error) {
	modelroutelog.Info("Validation for ModelRoute upon deletion", "name", obj.GetName())
	return nil, nil
}

func (v *ModelRouteCustomValidator) validate(ctx context.Context, mr *platformv1beta1.ModelRoute) error {
	pp := &platformv1beta1.ProviderPolicy{}
	if err := v.Client.Get(ctx, client.ObjectKey{Namespace: mr.GetNamespace(), Name: mr.Spec.ProviderPolicyRef}, pp); err != nil {
		return denyf("resolving providerPolicyRef %q: %v", mr.Spec.ProviderPolicyRef, err)
	}
	table, err := providerrouter.LoadJurisdictions(ctx, v.Client, providerrouter.DefaultSystemNamespace)
	if err != nil {
		return denyf("loading provider jurisdictions: %v", err)
	}
	decision := providerrouter.Evaluate(mr.Spec.Preference, pp.Spec, table)
	if !decision.Allowed {
		return denyf("ProviderPolicy %q denies this route: %s", pp.GetName(), decision.Reason)
	}
	// The policy's own dataResidency (M23). Tenant residency is checked where a route meets an
	// agent (the ManagedAgent webhook), since a ModelRoute itself names no tenant.
	if residency := providerrouter.CheckResidency(mr.Spec.Preference, pp.Spec.DataResidency, table); !residency.Allowed {
		return denyf("ProviderPolicy %q dataResidency denies this route: %s", pp.GetName(), residency.Reason)
	}
	return nil
}
