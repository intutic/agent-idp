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
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// modelTarget is where a ManagedAgent's model calls go, resolved from spec.model once for
// every facet that needs it (the ModelConfig, the harness env, the agent's and its sessions'
// LiteLLM keys, the guardian) so they cannot disagree.
//
// An ExternalAPI agent's target is its provider model. A self-hosted agent's (VLLM, SGLang,
// Ollama) is its ModelPool: the pool serves spec.baseModel at status.servingEndpoint and, once
// Serving, is registered in the platform's router under status.liteLLMModelName — the name
// the agent requests, so the router's per-key model scoping and spend attribution work
// exactly as they do for a provider model.
type modelTarget struct {
	// RouterModelName is the model requested through the router (LiteLLM).
	RouterModelName string
	// DirectModelName and DirectBaseURL are the upstream's own name and URL for the
	// router-less path (LiteLLM disabled: envtest, or a sandboxed agent without a guardian).
	DirectModelName string
	DirectBaseURL   string
	// Pool is the resolved ModelPool for a self-hosted backend; nil for ExternalAPI.
	Pool *platformv1beta1.ModelPool
}

// name is the model name an agent on the given path must request.
func (t modelTarget) name(routed bool) string {
	if routed {
		return t.RouterModelName
	}
	return t.DirectModelName
}

// modelTargetError says why a self-hosted agent's pool cannot serve it yet. Facets report it
// as a False condition (modelTargetOutcome), never as a reconcile error: the pool coming up
// is normal, and ManagedAgentReconciler watches ModelPools to re-run when it does.
type modelTargetError struct{ Reason, Message string }

func (e *modelTargetError) Error() string { return e.Reason + ": " + e.Message }

// modelTargetOutcome converts a modelTargetError into the facet outcome that reports it.
func modelTargetOutcome(err error) (subreconcilers.Outcome, bool) {
	var mte *modelTargetError
	if !errors.As(err, &mte) {
		return subreconcilers.Outcome{}, false
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: mte.Reason, Message: mte.Message}, true
}

// isSelfHosted reports whether backend is served by a ModelPool.
func isSelfHosted(backend string) bool {
	switch backend {
	case platformv1beta1.ModelBackendVLLM, platformv1beta1.ModelBackendSGLang, platformv1beta1.ModelBackendOllama:
		return true
	}
	return false
}

// backendEngine is the ModelPool serving engine each self-hosted backend names.
var backendEngine = map[string]string{
	platformv1beta1.ModelBackendVLLM:   platformv1beta1.ServingEngineVLLM,
	platformv1beta1.ModelBackendSGLang: platformv1beta1.ServingEngineSGLang,
	platformv1beta1.ModelBackendOllama: platformv1beta1.ServingEngineOllama,
}

// poolEngine is the engine a pool runs: Standalone's spec.serving.engine (vllm when unset),
// or vllm for RayService, which is Ray Serve LLM and therefore vLLM by construction.
func poolEngine(pool *platformv1beta1.ModelPool) string {
	if pool.Spec.Serving.Mode == servingModeStandalone && pool.Spec.Serving.Engine != "" {
		return pool.Spec.Serving.Engine
	}
	return platformv1beta1.ServingEngineVLLM
}

// resolveModelTarget resolves ma's model target. directBaseURL is the router-less upstream
// for an ExternalAPI agent (the operator's BaseURLOverride); a self-hosted agent's is its
// pool's servingEndpoint. routed says whether the caller sends calls through the router,
// which for a self-hosted agent also requires the pool to be registered there.
func resolveModelTarget(
	ctx context.Context, c client.Reader, routed bool, ma *platformv1beta1.ManagedAgent, directBaseURL string,
) (modelTarget, error) {
	if !isSelfHosted(ma.Spec.Model.Backend) {
		if len(ma.Spec.Model.LoraAdapters) > 0 {
			return modelTarget{}, &modelTargetError{Reason: "LoraAdaptersUnsupported",
				Message: "spec.model.loraAdapters picks an adapter its ModelPool serves; a " + ma.Spec.Model.Backend + " model has none"}
		}
		return modelTarget{RouterModelName: ma.Spec.Model.Model, DirectModelName: ma.Spec.Model.Model, DirectBaseURL: directBaseURL}, nil
	}
	if ma.Spec.Model.ModelPoolRef == "" {
		// The CRD's CEL rule requires it; an object admitted without the rule reports it.
		return modelTarget{}, &modelTargetError{Reason: "ModelPoolRefMissing",
			Message: "spec.model.modelPoolRef must name the ModelPool serving a " + ma.Spec.Model.Backend + " agent"}
	}
	pool := &platformv1beta1.ModelPool{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Spec.Model.ModelPoolRef}, pool); err != nil {
		if apierrors.IsNotFound(err) {
			return modelTarget{}, &modelTargetError{Reason: "ModelPoolNotFound",
				Message: fmt.Sprintf("ModelPool %s/%s not found", ma.Namespace, ma.Spec.Model.ModelPoolRef)}
		}
		return modelTarget{}, fmt.Errorf("resolving modelPoolRef %q: %w", ma.Spec.Model.ModelPoolRef, err)
	}
	if want, got := backendEngine[ma.Spec.Model.Backend], poolEngine(pool); want != got {
		return modelTarget{}, &modelTargetError{Reason: "ModelPoolEngineMismatch",
			Message: fmt.Sprintf("backend %s needs a pool running %s; ModelPool %s runs %s", ma.Spec.Model.Backend, want, pool.Name, got)}
	}
	if serving := apimeta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing); serving == nil || serving.Status != metav1.ConditionTrue || pool.Status.ServingEndpoint == "" {
		msg := "ModelPool " + pool.Name + " is not Serving yet"
		if serving != nil && serving.Reason != "" {
			msg += ": " + serving.Reason
			if serving.Message != "" {
				msg += " (" + serving.Message + ")"
			}
		}
		return modelTarget{}, &modelTargetError{Reason: "ModelPoolNotServing", Message: msg}
	}
	if routed && pool.Status.LiteLLMModelName == "" {
		return modelTarget{}, &modelTargetError{Reason: "ModelPoolNotRegistered",
			Message: "ModelPool " + pool.Name + " is Serving but not yet registered in the model router (see its RouterRegistered condition)"}
	}
	routerModel := pool.Status.LiteLLMModelName
	if objective := ma.Spec.Model.Objective; objective != "" {
		if _, ok := pool.Spec.Routing.Objective(objective); !ok {
			return modelTarget{}, &modelTargetError{Reason: "ModelPoolObjectiveNotFound",
				Message: fmt.Sprintf("ModelPool %s declares no routing.objectives entry %q", pool.Name, objective)}
		}
		if routed && !slices.Contains(pool.Status.Objectives, objective) {
			return modelTarget{}, &modelTargetError{Reason: "ModelPoolNotRegistered",
				Message: fmt.Sprintf("ModelPool %s's objective %q is not yet registered in the model router", pool.Name, objective)}
		}
		routerModel = litellm.PoolObjectiveModelName(pool.Namespace, pool.Name, objective)
	}
	if refs := ma.Spec.Model.LoraAdapters; len(refs) > 0 {
		return adapterTarget(pool, refs, ma.Spec.Model.Objective, routed)
	}
	return modelTarget{
		RouterModelName: routerModel,
		DirectModelName: pool.Spec.BaseModel,
		DirectBaseURL:   pool.Status.ServingEndpoint,
		Pool:            pool,
	}, nil
}

// adapterTarget is an agent's model target on one of its pool's LoRA adapters: that adapter's own
// router model (an agent's key allows one model, so one adapter), served by the replicas that
// loaded it.
func adapterTarget(pool *platformv1beta1.ModelPool, refs []platformv1beta1.LoraAdapterRef, objective string, routed bool) (modelTarget, error) {
	fail := func(msg string) (modelTarget, error) {
		return modelTarget{}, &modelTargetError{Reason: "LoraAdapterUnavailable", Message: msg}
	}
	if len(refs) > 1 {
		return fail("spec.model.loraAdapters names more than one adapter; an agent's key allows one model, so name one")
	}
	if objective != "" {
		return fail("spec.model.objective and spec.model.loraAdapters cannot both be set: an objective routes the base model")
	}
	ref := refs[0]
	i := slices.IndexFunc(pool.Spec.Adapters, func(a platformv1beta1.ModelPoolAdapter) bool { return a.Name == ref.Name })
	if i < 0 {
		return fail(fmt.Sprintf("ModelPool %s serves no adapter %q (its spec.adapters)", pool.Name, ref.Name))
	}
	if ref.URI != "" || (ref.ArtifactRef != "" && ref.ArtifactRef != pool.Spec.Adapters[i].ArtifactRef) {
		return fail(fmt.Sprintf("ModelPool %s's adapter %q loads ModelArtifact %s; leave the agent's uri and artifactRef unset or matching",
			pool.Name, ref.Name, pool.Spec.Adapters[i].ArtifactRef))
	}
	if routed && !slices.Contains(pool.Status.LoadedAdapters, ref.Name) {
		return modelTarget{}, &modelTargetError{Reason: "ModelPoolNotRegistered",
			Message: fmt.Sprintf("ModelPool %s's adapter %q is not loaded and registered in the model router yet", pool.Name, ref.Name)}
	}
	served := adapterName(pool, ref.Name)
	return modelTarget{
		RouterModelName: litellm.PoolAdapterModelName(pool.Namespace, pool.Name, ref.Name),
		DirectModelName: served,
		DirectBaseURL:   fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", served, pool.Namespace, vllmstandalone.ServingPort),
		Pool:            pool,
	}, nil
}
