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
	"github.com/ishangupta-ds/agent-idp/pkg/gateway"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// +kubebuilder:rbac:groups=kagent.dev,resources=agents,verbs=get;list;watch;create;update;patch;delete

// KagentHarnessReconciler implements the harness sub-reconciler for harness.type in
// {Declarative, Custom} by applying a kagent Agent (Declarative or BYO, respectively).
// Catalog harness types (OpenHands, ClaudeCode, ...) are sandboxed by default per the
// implementation plan's harness strategy and land in M5 — this reconciler reports
// NotImplemented for them, matching the M2 stub's contract.
type KagentHarnessReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride is passed straight through to BuildBYOAgent's AGENTIDP_MODEL_BASE_URL
	// env var for Custom harnesses — see KagentModelReconciler's field doc for why this
	// exists and its production lifetime (until M7's router).
	BaseURLOverride string

	// KagentNamespace is where kagent-controller (the A2A gateway every invocation goes
	// through) is installed. Defaults to kagent.DefaultNamespace when empty.
	KagentNamespace string

	// GatewayName/GatewayNamespace, when both set, are threaded into BuildBYOAgent as the
	// harness's AGENTIDP_A2A_URL env var (see harness.BuildEnv's doc) — computed here via
	// gateway.Endpoint rather than waiting for GatewayReconciler to actually run, since
	// it's a pure function of already-known values. Empty GatewayName disables this (no
	// gateway configured for this install), matching GatewayReconciler's own gate.
	GatewayName      string
	GatewayNamespace string
}

var _ subreconcilers.SubReconciler = (*KagentHarnessReconciler)(nil)

func (r *KagentHarnessReconciler) Name() string { return facetHarness }

func (r *KagentHarnessReconciler) ConditionType() string {
	return platformv1alpha1.ConditionHarnessReady
}

func (r *KagentHarnessReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	// A sandboxed harness runs directly inside an agent-sandbox Sandbox (SandboxReconciler
	// owns it end-to-end, including ma.Status.Endpoint) — kagent has no role for it. Without
	// this check, a Custom harness with sandbox.enabled=true got BOTH a kagent BYO
	// Deployment AND a Sandbox pod (found live, kind, Aug 2026): wasted resources, and
	// whichever sub-reconciler ran last on a given pass clobbered the other's
	// ma.Status.Endpoint value.
	if ma.Spec.Sandbox.Enabled {
		return subreconcilers.NotRequested("SandboxOwnsHarness"), nil
	}

	resolvedTools, err := resolveAgentTools(ctx, r.Client, ma)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving tools: %w", err)
	}

	var desired *unstructured.Unstructured

	switch ma.Spec.Harness.Type {
	case platformv1alpha1.HarnessTypeDeclarative:
		desired, err = kagent.BuildDeclarativeAgent(ma, mcpTools(resolvedTools))
	case platformv1alpha1.HarnessTypeCustom:
		desired, err = kagent.BuildBYOAgent(ma, ma.Spec.Harness.Image, r.BaseURLOverride, envTools(resolvedTools), r.a2aURL(ma))
	default:
		return subreconcilers.NotImplemented("HarnessCatalogNotImplemented"), nil
	}
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building Agent: %w", err)
	}

	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying Agent: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(kagent.AgentGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back Agent: %w", err)
	}

	// Set regardless of readiness: it becomes a valid, invokable URL exactly once the
	// Ready condition below goes true, and callers should not have to re-derive it.
	ma.Status.Endpoint = kagent.AgentEndpoint(ma, r.namespace())

	ready, msg := kagent.AgentReady(live)
	if ready {
		return subreconcilers.Reconciled("AgentReady"), nil
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "AgentNotReady", Message: msg}, nil
}

func (r *KagentHarnessReconciler) Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error {
	switch ma.Spec.Harness.Type {
	case platformv1alpha1.HarnessTypeDeclarative, platformv1alpha1.HarnessTypeCustom:
	default:
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kagent.AgentGVK)
	obj.SetName(kagent.AgentName(ma))
	obj.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, obj))
}

func (r *KagentHarnessReconciler) namespace() string {
	if r.KagentNamespace != "" {
		return r.KagentNamespace
	}
	return kagent.DefaultNamespace
}

// a2aURL returns the AGENTIDP_A2A_URL value to inject into ma's harness container — see
// this type's GatewayName field doc.
func (r *KagentHarnessReconciler) a2aURL(ma *platformv1alpha1.ManagedAgent) string {
	if r.GatewayName == "" {
		return ""
	}
	return gateway.Endpoint(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name)
}
