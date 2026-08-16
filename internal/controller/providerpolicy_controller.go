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

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// ProviderPolicyReconciler reconciles a ProviderPolicy object.
//
// SCOPE NOTE (M11 follow-up — this reconciler was previously an empty kubebuilder stub):
// ProviderPolicy enforcement itself does NOT depend on this reconciler at all and never
// has — pkg/providerrouter.Evaluate is called synchronously, at admission time, directly
// by the ManagedAgent and ModelRoute validating webhooks (each does its own live
// client.Get of the referenced ProviderPolicy), and the CRD's own CEL XValidation rule
// (providerpolicy_types.go) rejects the one cross-field invariant that matters — a PRC
// provider in allowedProviders while PRC is a denied jurisdiction — before the object can
// even be admitted. This reconciler's only real job is to surface a Ready condition so
// `kubectl get providerpolicy` has something meaningful in its status, matching every other
// CRD's convention in this codebase.
//
// What this reconciler explicitly does NOT do: render ProviderPolicy-conditioned LiteLLM
// model_list entries (the plan's "config omission" enforcement layer — PRC-gated model_list
// entries "rendered only if some ProviderPolicy allows them"). That remains unbuilt:
// charts/agent-idp's litellm-config ConfigMap is a static, values-driven list today, and
// building a dynamic renderer correctly needs (a) a real Helm/operator ownership decision
// for that ConfigMap (SSA vs. chart-templated — the two would otherwise fight over the same
// "config.yaml" key on every reconcile/upgrade) and (b) a verified LiteLLM-native prefix for
// each of the 11 PRC providers, of which only 5 (deepseek, qwen, kimi, minimax, glm) have a
// documented mapping anywhere in this codebase or the plan; the other 6 (doubao, ernie,
// hunyuan, stepfun, yi, spark) have none. Neither is safe to guess at without a real
// provider account to verify against, unlike everything else in this milestone that was
// live-verified on the kind cluster.
type ProviderPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=providerpolicies/finalizers,verbs=update

func (r *ProviderPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pp := &platformv1alpha1.ProviderPolicy{}
	if err := r.Get(ctx, req.NamespacedName, pp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Nothing left to validate beyond what the CRD's own CEL rule + enum/MaxItems markers
	// already enforce at admission — by the time an object reaches here it is, by
	// construction, internally consistent. Ready just confirms it's being watched.
	setCondition(&pp.Status.Conditions, pp.Generation, platformv1alpha1.ConditionReady,
		metav1.ConditionTrue, "Observed", "")
	return ctrl.Result{}, r.Status().Update(ctx, pp)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProviderPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ProviderPolicy{}).
		Named("providerpolicy").
		Complete(r)
}
