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
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// ensureLiteLLMVirtualKeySecret converges ma's LiteLLM virtual key to its current spec and
// returns the name of the k8s Secret holding it (key kagent.APIKeySecretKey), creating that
// Secret the one time LiteLLM actually generates a new key. Shared by
// KagentModelReconciler (the ExternalAPI-via-kagent path) and SandboxReconciler (the
// sandboxed-harness-via-guardian path, M6) — both need the exact same "create once, sync
// attributes on every later pass" behavior against the same alias convention
// (litellm.KeyAlias(ma.Namespace, ma.Name)), and letting them diverge would risk the two
// paths fighting over the same LiteLLM key under different assumptions. modelName is the
// router model the key is scoped to (modelTarget.RouterModelName). maxBudget caps the key's
// total spend (nil for none): an External agent's key carries guardrails.costCeilingUSD, since
// no guardian of the platform's sits in its model calls to enforce it per run.
func ensureLiteLLMVirtualKeySecret(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, liteLLM *litellm.Client, ma *platformv1beta1.ManagedAgent, modelName string,
	maxBudget *float64,
) (string, error) {
	alias := litellm.KeyAlias(ma.Namespace, ma.Name)

	var teamID string
	if ma.Spec.TenantRef != "" {
		teamID = litellm.TeamID(ma.Spec.TenantRef)
	}

	result, err := liteLLM.EnsureKey(ctx, alias, litellm.KeyOptions{
		Models:    []string{modelName},
		MaxBudget: maxBudget,
		TeamID:    teamID,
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
	if err := controllerutil.SetControllerReference(ma, secret, scheme); err != nil {
		return "", fmt.Errorf("setting owner reference on virtual-key secret: %w", err)
	}
	err = c.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		// A freshly minted key must replace whatever the Secret holds: the old key was
		// deleted in LiteLLM (M23's residency revocation is the path that re-mints for an
		// agent whose Secret survived), so keeping it would leave the agent unable to call.
		existing := &corev1.Secret{}
		if err = c.Get(ctx, client.ObjectKeyFromObject(secret), existing); err == nil {
			existing.Data = map[string][]byte{kagent.APIKeySecretKey: []byte(result.Key)}
			err = c.Update(ctx, existing)
		}
	}
	if err != nil {
		return "", fmt.Errorf("writing virtual-key secret: %w", err)
	}
	return alias, nil
}
