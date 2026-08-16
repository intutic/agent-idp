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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
)

// +kubebuilder:rbac:groups=kagent.dev,resources=modelconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create

// KagentModelReconciler implements the model sub-reconciler for
// ManagedAgent.spec.model.backend == "ExternalAPI" by applying a kagent ModelConfig. VLLM/
// SGLang/Ollama backends (M8) are not yet handled — this reconciler defers to
// NotImplemented for anything else, matching the M2 stub's contract so callers can swap
// this in without changing the fan-out/condition-type wiring.
//
// M7 rewire: when LiteLLM is configured, every ExternalAPI ManagedAgent gets its own
// LiteLLM virtual key (see ensureVirtualKey) and the ModelConfig points at LiteLLM's
// OpenAI-compatible endpoint instead of the provider directly or BaseURLOverride — this is
// the real budget/revocation enforcement path. LiteLLM nil (tests, envtest, and a future
// admission-gated direct-provider escape hatch) falls back to the M4 behavior unchanged.
type KagentModelReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride, when non-empty, is used as every ExternalAPI ModelConfig's base
	// URL regardless of provider, UNLESS LiteLLM is configured (which takes priority —
	// see LiteLLMBaseURL). This is how kind/CI e2e pointed every agent at mockllm
	// directly before M7; still used by envtest and any LiteLLM-disabled path.
	BaseURLOverride string

	// LiteLLM is the M7 provider-router client. Nil disables the LiteLLM-mediated path
	// entirely (see the type doc).
	LiteLLM *litellm.Client
	// LiteLLMBaseURL is LiteLLM's in-cluster OpenAI-compatible endpoint (e.g.
	// "http://litellm.agentidp-system.svc.cluster.local:4000/v1"). Required when LiteLLM
	// is non-nil; ignored otherwise.
	LiteLLMBaseURL string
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

	baseURL := r.BaseURLOverride
	var apiKeySecretOverride string
	if r.LiteLLM != nil {
		secretName, err := r.ensureVirtualKey(ctx, ma)
		if err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("ensuring LiteLLM virtual key: %w", err)
		}
		baseURL = r.LiteLLMBaseURL
		apiKeySecretOverride = secretName
	}

	desired, err := kagent.BuildModelConfig(ma, baseURL, apiKeySecretOverride)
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

// ensureVirtualKey converges ma's LiteLLM virtual key to its current spec (model, tenant
// team, metadata) and returns the name of the k8s Secret holding it, creating that Secret
// the one time LiteLLM actually generates a new key (LiteLLM never returns a previously
// generated key's plaintext again — see pkg/litellm's doc — so there is nothing to sync
// into the Secret on later passes, only the key's LiteLLM-side attributes).
func (r *KagentModelReconciler) ensureVirtualKey(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (string, error) {
	alias := litellm.KeyAlias(ma.Namespace, ma.Name)

	var teamID string
	if ma.Spec.TenantRef != "" {
		teamID = litellm.TeamID(ma.Spec.TenantRef)
	}

	result, err := r.LiteLLM.EnsureKey(ctx, alias, litellm.KeyOptions{
		Models: []string{ma.Spec.Model.Model},
		TeamID: teamID,
		Metadata: map[string]string{
			"tenant": ma.Spec.TenantRef,
			"agent":  ma.Name,
		},
	})
	if err != nil {
		return "", err
	}
	if !result.Created {
		return alias, nil
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: alias, Namespace: ma.Namespace},
		StringData: map[string]string{kagent.APIKeySecretKey: result.Key},
	}
	if err := controllerutil.SetControllerReference(ma, secret, r.Applier.Scheme); err != nil {
		return "", fmt.Errorf("setting owner reference on virtual-key secret: %w", err)
	}
	if err := r.Client.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("creating virtual-key secret: %w", err)
	}
	return alias, nil
}

func (r *KagentModelReconciler) Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error {
	if ma.Spec.Model.Backend != platformv1alpha1.ModelBackendExternalAPI {
		return nil
	}
	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteKey(ctx, litellm.KeyAlias(ma.Namespace, ma.Name)); err != nil {
			return fmt.Errorf("deleting LiteLLM virtual key: %w", err)
		}
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kagent.ModelConfigGVK)
	obj.SetName(kagent.ModelConfigName(ma))
	obj.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, obj))
}
