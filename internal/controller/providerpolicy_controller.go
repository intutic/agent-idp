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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ProviderPolicyReconciler reconciles a ProviderPolicy object.
//
// Enforcement does not live here: pkg/providerrouter.Evaluate is called synchronously, at admission time, directly
// by the ManagedAgent and ModelRoute validating webhooks (each does its own live
// client.Get of the referenced ProviderPolicy), and the CRD's own CEL XValidation rule
// (providerpolicy_types.go) rejects the one cross-field invariant that matters — a PRC
// provider in allowedProviders while PRC is a denied jurisdiction — before the object can
// even be admitted. This reconciler's only real job is to surface a Ready condition so
// `kubectl get providerpolicy` has something meaningful in its status, matching every other
// CRD's convention in this codebase.
//
// Decided, not pending: LiteLLM's model_list is NOT filtered per ProviderPolicy. Admission
// is the enforcement point — an agent or route naming a denied provider is refused before it
// exists, so a model_list entry nothing may reference is inert. Filtering the list would
// also need a second writer on the chart-owned litellm-config ConfigMap (SSA against Helm's
// own "config.yaml" key on every upgrade) and a verified LiteLLM prefix for every listed PRC
// provider; six of the eleven have none, and none is verifiable without a provider account.
// The trigger for revisiting is a LiteLLM deployment that admits models outside this
// operator's admission path.
type ProviderPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies/finalizers,verbs=update

func (r *ProviderPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pp := &platformv1beta1.ProviderPolicy{}
	if err := r.Get(ctx, req.NamespacedName, pp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Nothing left to validate beyond what the CRD's own CEL rule + enum/MaxItems markers
	// already enforce at admission — by the time an object reaches here it is, by
	// construction, internally consistent. Ready just confirms it's being watched.
	setCondition(&pp.Status.Conditions, pp.Generation, platformv1beta1.ConditionReady,
		metav1.ConditionTrue, "Observed", "")
	return ctrl.Result{}, r.Status().Update(ctx, pp)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProviderPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ProviderPolicy{}).
		Named("providerpolicy").
		Complete(r)
}
