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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// +kubebuilder:rbac:groups=kagent.dev,resources=modelconfigs,verbs=get;list;watch;create;update;patch;delete

// KagentModelReconciler implements the model sub-reconciler for
// ManagedAgent.spec.model.backend == "ExternalAPI" by applying a kagent ModelConfig. VLLM/
// SGLang/Ollama backends (M8) and the policy re-check (M7) are not yet handled — this
// reconciler defers to NotImplemented for anything else, matching the M2 stub's contract so
// callers can swap this in without changing the fan-out/condition-type wiring.
type KagentModelReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride, when non-empty, is used as every ExternalAPI ModelConfig's base
	// URL regardless of provider. This is how kind/CI e2e points every agent at mockllm
	// without real provider keys; empty in production. M7's provider router replaces
	// this mechanism (guardian sidecar / router base URL, resolved per-request, budgeted
	// and policy-checked) — this field is a deliberately narrow placeholder until then.
	BaseURLOverride string
}

var _ subreconcilers.SubReconciler = (*KagentModelReconciler)(nil)

func (r *KagentModelReconciler) Name() string { return facetModel }

func (r *KagentModelReconciler) ConditionType() string {
	return platformv1alpha1.ConditionModelReady
}

func (r *KagentModelReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	if ma.Spec.Model.Backend != platformv1alpha1.ModelBackendExternalAPI {
		return subreconcilers.NotImplemented("BackendNotImplemented"), nil
	}

	desired, err := kagent.BuildModelConfig(ma, r.BaseURLOverride)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building ModelConfig: %w", err)
	}
	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying ModelConfig: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(kagent.ModelConfigGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back ModelConfig: %w", err)
	}

	ready, msg := kagent.ModelConfigReady(live)
	if ready {
		return subreconcilers.Reconciled("ModelConfigAccepted"), nil
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ModelConfigNotAccepted", Message: msg}, nil
}

func (r *KagentModelReconciler) Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error {
	if ma.Spec.Model.Backend != platformv1alpha1.ModelBackendExternalAPI {
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kagent.ModelConfigGVK)
	obj.SetName(kagent.ModelConfigName(ma))
	obj.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, obj))
}
