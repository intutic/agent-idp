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
	"cmp"
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/kai"
)

// defaultPDSidecarImage is llm-d's routing sidecar a disaggregated pool's decode replicas run
// (hack/versions.env LLM_D_ROUTER_VERSION).
const defaultPDSidecarImage = "ghcr.io/llm-d/llm-d-router-disagg-sidecar:v1.0.0"

// reconcilePrefill applies a disaggregated pool's prefill Deployment and swaps *dep for its decode
// one, which the caller applies as the pool's Deployment; for any other pool it deletes a prefill
// Deployment left from before.
func (r *ModelPoolReconciler) reconcilePrefill(ctx context.Context, pool *platformv1beta1.ModelPool, load modelsync.Load, claim, kaiQueue string, dep **appsv1.Deployment) error {
	if !vllmstandalone.Disaggregated(pool) || poolEngine(pool) != platformv1beta1.ServingEngineVLLM {
		stale := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: vllmstandalone.PrefillDeploymentName(pool), Namespace: pool.Namespace}}
		if err := r.Delete(ctx, stale); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("removing the pool's prefill Deployment: %w", err)
		}
		return nil
	}
	prefill, decode := vllmstandalone.BuildDisaggregated(pool, r.vllmStandaloneImage(), cmp.Or(r.PDSidecarImage, defaultPDSidecarImage), load,
		r.kaiMemoryIsolated())
	if claim != "" {
		hardware.UseClaim(&prefill.Spec.Template.Spec, claim)
	}
	if kaiQueue != "" {
		kai.Schedule(&prefill.Spec.Template, kaiQueue)
	}
	if err := r.Applier.Apply(ctx, prefill, pool); err != nil {
		return fmt.Errorf("applying the pool's prefill Deployment: %w", err)
	}
	*dep = decode
	return nil
}
