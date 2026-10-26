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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/providerrouter"
)

// reasonProviderPolicyDenied is ModelReady's reason when provider policy or data residency
// denies the agent's model at runtime. AgentSessionReconciler keys off it to revoke the
// session keys the kagent 1.0 path calls the model with, as this facet revokes the agent's.
const reasonProviderPolicyDenied = "ProviderPolicyDenied"

// +kubebuilder:rbac:groups=api.kagent.dev,resources=modelconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create

// KagentModelReconciler implements the model sub-reconciler: it renders the kagent
// ModelConfig every backend's model calls go through.
//
// ExternalAPI agents talk to their provider; self-hosted agents (VLLM, SGLang, Ollama) talk
// to their ModelPool (spec.model.modelPoolRef), which must be Serving — and, when LiteLLM is
// configured, registered in it (ModelPool.status.liteLLMModelName) — before the agent's
// ModelReady goes True. Both are resolved by resolveModelTarget (model_target.go), so the
// ModelConfig, the harness env, the agent's and its sessions' virtual keys and the guardian
// all request the same model.
//
// M7 rewire: when LiteLLM is configured, every agent gets its own LiteLLM virtual key (see
// ensureLiteLLMVirtualKeySecret) scoped to that model, and the ModelConfig points at
// LiteLLM's OpenAI-compatible endpoint (or the agent's guardian in front of it) — the real
// budget/revocation enforcement path. LiteLLM nil (tests, envtest, and a future
// admission-gated direct-provider escape hatch) points the ModelConfig at the upstream
// itself: BaseURLOverride for a provider model, the pool's servingEndpoint for a pool.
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

	// GatewayName/GatewayNamespace locate the shared Gateway, whose /llm/ route is where an
	// External agent with a model calls the router (status.modelAccess).
	GatewayName      string
	GatewayNamespace string

	// KagentAPI is the kagent API version the ModelConfig is rendered at.
	// The spec fields this adapter sets are identical across both, so only the apiVersion moves.
	KagentAPI kagent.API
}

var _ subreconcilers.SubReconciler = (*KagentModelReconciler)(nil)

func (r *KagentModelReconciler) Name() string { return facetModel }

func (r *KagentModelReconciler) ConditionType() string {
	return platformv1beta1.ConditionModelReady
}

func (r *KagentModelReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if isExternal(ma) {
		return r.reconcileExternal(ctx, ma)
	}
	if isVendorModel(ma) {
		return r.reconcileVendor(ctx, ma)
	}
	routed := r.LiteLLM != nil
	target, err := resolveModelTarget(ctx, r.Client, routed, ma, r.BaseURLOverride)
	if o, ok := modelTargetOutcome(err); ok {
		return o, nil
	} else if err != nil {
		return subreconcilers.Outcome{}, err
	}

	if ma.Spec.Model.Backend == platformv1beta1.ModelBackendExternalAPI {
		// M23: re-check provider policy and data residency at runtime — the webhook checked at
		// admission, but a Tenant's residency, a ProviderPolicy, or the jurisdiction table can
		// change afterwards. A violation revokes the agent's LiteLLM key, cutting off model
		// access, rather than only reporting it. A self-hosted model never leaves the cluster,
		// so residency is decided by where its pool runs, not here.
		decision, err := providerrouter.CheckAgent(ctx, r.Client, ma, "")
		if err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("checking model provider policy: %w", err)
		}
		if !decision.Allowed {
			if r.LiteLLM != nil {
				if err := r.LiteLLM.DeleteKey(ctx, litellm.KeyAlias(ma.Namespace, ma.Name)); err != nil {
					return subreconcilers.Outcome{}, fmt.Errorf("revoking LiteLLM virtual key after policy denial: %w", err)
				}
			}
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonProviderPolicyDenied, Message: decision.Reason}, nil
		}
	}

	baseURL := target.DirectBaseURL
	var apiKeySecretOverride string
	if routed {
		secretName, err := ensureLiteLLMVirtualKeySecret(ctx, r.Client, r.Applier.Scheme, r.LiteLLM, ma, target.RouterModelName, nil)
		if err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("ensuring LiteLLM virtual key: %w", err)
		}
		baseURL = r.LiteLLMBaseURL
		apiKeySecretOverride = secretName
		// A kagent-routed agent with a resolvable GuardrailPolicy talks to its guardian
		// Deployment (guardian.go), which holds the key above; the ModelConfig then carries a
		// placeholder so neither kagent's pod nor a Substrate actor ever sees the credential.
		gp, err := resolveGuardianPolicy(ctx, r.Client, ma)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
		if guardianModeFor(ma, true, gp) == guardianDeployment {
			if err := r.Applier.Apply(ctx, buildGuardianPlaceholderSecret(ma), ma); err != nil {
				return subreconcilers.Outcome{}, fmt.Errorf("applying guardian placeholder secret: %w", err)
			}
			baseURL = GuardianProxyURL(ma)
			apiKeySecretOverride = guardianPlaceholderSecretName(ma)
		}
	}
	// The model call carries the SESSION's key, not the agent's — the router sends it as the A2A
	// bearer and the ADK passes it through (see ModelConfigOptions.APIKeyPassthrough and
	// AgentSessionReconciler.LiteLLM). The agent key minted above stays the guardian's.
	passthrough := routed

	desired, err := kagent.BuildModelConfigWithOptions(r.KagentAPI, ma, kagent.ModelConfigOptions{
		BaseURL: baseURL, APIKeySecret: apiKeySecretOverride, APIKeyPassthrough: passthrough, Model: target.name(routed)})
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building ModelConfig: %w", err)
	}
	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying ModelConfig: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(r.KagentAPI.ModelConfigGVK())
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back ModelConfig: %w", err)
	}

	ready, msg := kagent.ModelConfigReady(live)
	if ready {
		return subreconcilers.Reconciled("ModelConfigAccepted"), nil
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ModelConfigNotAccepted", Message: msg}, nil
}

// reconcileVendor is a vendor-hosted model's facet: no ModelConfig and no router key, as the
// harness calls the vendor itself through its egress gateway (guardian.go, vendor.go). Ready
// when the provider policy allows the vendor and its credential Secret exists; a denial also
// takes the vendor out of the gateway's config (renderConfig), which then refuses its hosts.
func (r *KagentModelReconciler) reconcileVendor(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	decision, err := providerrouter.CheckAgent(ctx, r.Client, ma, "")
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("checking model provider policy: %w", err)
	}
	if !decision.Allowed {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonProviderPolicyDenied, Message: decision.Reason}, nil
	}
	err = vendorCredentialPresent(ctx, r.Client, ma)
	if o, ok := modelTargetOutcome(err); ok {
		return o, nil
	}
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	return subreconcilers.Reconciled("VendorHosted"), nil
}

func (r *KagentModelReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteKey(ctx, litellm.KeyAlias(ma.Namespace, ma.Name)); err != nil {
			return fmt.Errorf("deleting LiteLLM virtual key: %w", err)
		}
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(r.KagentAPI.ModelConfigGVK())
	obj.SetName(kagent.ModelConfigName(ma))
	obj.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, obj))
}
