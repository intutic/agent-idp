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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/harness"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
	"github.com/ishangupta-ds/agent-idp/pkg/sandbox"
)

// ttlFieldManager is a field manager distinct from platformv1alpha1.FieldManager, owning
// only SandboxClaim.spec.lifecycle.shutdownTime/shutdownPolicy. Bootstrapping or refreshing
// the TTL deadline through a separate field manager means it never conflicts with (or gets
// silently reset forward by) the main claim Apply's ownership of warmPoolRef/
// additionalPodMetadata — see pkg/sandbox.BuildClaim's doc.
const ttlFieldManager = "agentidp-ttl"

// defaultSandboxTTL applies when ManagedAgent.spec.sandbox.ttlSeconds is 0. Its kubebuilder
// marker carries no default (unlike most optional fields here), and Go's int32 zero value
// makes "unset" and "explicitly 0" indistinguishable at this layer anyway, so both read as
// "use the platform default" rather than "never expire." A CRD-level default matching this
// constant is a reasonable follow-up once real usage data shows what operators actually want.
const defaultSandboxTTL = 30 * time.Minute

// +kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxtemplates;sandboxwarmpools;sandboxclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch

// SandboxReconciler implements the sandbox sub-reconciler for ManagedAgent.spec.sandbox by
// claiming an agent-sandbox Sandbox — against a shared, pre-provisioned SandboxWarmPool when
// ma.Spec.Sandbox.WarmPool is set (the common case after defaulting), or an auto-created,
// per-agent SandboxTemplate/SandboxWarmPool when it's left empty (the Custom-harness
// cold-start fallback — see the ManagedAgent defaulting webhook and
// pkg/sandbox.BuildSandboxTemplate's doc for why Custom harnesses can't share a pool).
type SandboxReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride is threaded into the auto-created per-agent SandboxTemplate's harness
	// env, mirroring KagentModelReconciler's field of the same name/purpose.
	BaseURLOverride string

	// KagentNamespace and SystemNamespace are the two in-cluster namespaces a sandboxed
	// harness's NetworkPolicy allows egress to — see pkg/sandbox.BuildNetworkPolicy's doc.
	// Default to kagent.DefaultNamespace / platformv1alpha1's operator namespace convention
	// when empty.
	KagentNamespace string
	SystemNamespace string
}

var _ subreconcilers.SubReconciler = (*SandboxReconciler)(nil)

func (r *SandboxReconciler) Name() string { return facetSandbox }

func (r *SandboxReconciler) ConditionType() string {
	return platformv1alpha1.ConditionSandboxReady
}

func (r *SandboxReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	if !ma.Spec.Sandbox.Enabled {
		return subreconcilers.NotRequested("SandboxDisabled"), nil
	}

	warmPoolName := ma.Spec.Sandbox.WarmPool
	if warmPoolName == "" {
		var err error
		warmPoolName, err = r.reconcileAutoPool(ctx, ma)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
	}

	desired, err := sandbox.BuildClaim(ma, warmPoolName)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building SandboxClaim: %w", err)
	}
	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying SandboxClaim: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back SandboxClaim: %w", err)
	}

	deadline, err := r.reconcileTTL(ctx, ma, live)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reconciling SandboxClaim TTL: %w", err)
	}
	ma.Status.SandboxTTLDeadline = deadline

	ready, msg := sandbox.ClaimReady(live)
	if !ready {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SandboxClaimNotReady", Message: msg}, nil
	}

	if err := r.resolveEndpoint(ctx, ma, live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving Sandbox endpoint: %w", err)
	}
	return subreconcilers.Reconciled("SandboxClaimReady"), nil
}

// reconcileAutoPool applies the per-agent SandboxTemplate/SandboxWarmPool this ManagedAgent
// owns outright and returns the pool's name for the caller's claim to reference.
func (r *SandboxReconciler) reconcileAutoPool(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (string, error) {
	image := ma.Spec.Harness.Image
	if image == "" {
		return "", fmt.Errorf("sandbox.warmPool is empty and harness.image is unset: nothing to build a per-agent SandboxTemplate from")
	}

	template, err := sandbox.BuildSandboxTemplate(
		ma, image, r.BaseURLOverride, ma.Namespace, r.kagentNamespace(), r.systemNamespace())
	if err != nil {
		return "", fmt.Errorf("building SandboxTemplate: %w", err)
	}
	if err := r.Applier.Apply(ctx, template, ma); err != nil {
		return "", fmt.Errorf("applying SandboxTemplate: %w", err)
	}

	pool, err := sandbox.BuildWarmPool(ma)
	if err != nil {
		return "", fmt.Errorf("building SandboxWarmPool: %w", err)
	}
	if err := r.Applier.Apply(ctx, pool, ma); err != nil {
		return "", fmt.Errorf("applying SandboxWarmPool: %w", err)
	}

	return sandbox.WarmPoolName(ma), nil
}

// reconcileTTL sets SandboxClaim.spec.lifecycle.shutdownTime exactly once, the first time
// this claim is observed without one, and returns the effective deadline (freshly bootstrapped
// or previously set) for the caller to mirror onto ma.Status.SandboxTTLDeadline. See the
// ttlFieldManager doc for why bootstrapping is a separate, narrowly-scoped Apply rather than
// part of BuildClaim's desired state. Refreshing the deadline on real activity is M9's
// concern (ActivityProvider is a no-op until then — see phase.go — so there is no real
// signal to refresh on yet).
func (r *SandboxReconciler) reconcileTTL(ctx context.Context, ma *platformv1alpha1.ManagedAgent, live *unstructured.Unstructured) (*metav1.Time, error) {
	if existing, found, _ := unstructured.NestedString(live.Object, "spec", "lifecycle", "shutdownTime"); found {
		parsed, err := time.Parse(time.RFC3339, existing)
		if err != nil {
			return nil, fmt.Errorf("parsing existing shutdownTime %q: %w", existing, err)
		}
		t := metav1.NewTime(parsed)
		return &t, nil
	}

	ttl := time.Duration(ma.Spec.Sandbox.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultSandboxTTL
	}
	deadline := time.Now().Add(ttl)

	patch, err := sandbox.BuildTTLPatch(ma, deadline)
	if err != nil {
		return nil, err
	}
	if err := r.Client.Patch(ctx, patch, client.Apply, //nolint:staticcheck // see Applier.Apply's identical rationale
		client.FieldOwner(ttlFieldManager), client.ForceOwnership); err != nil {
		return nil, err
	}
	t := metav1.NewTime(deadline)
	return &t, nil
}

// resolveEndpoint fetches the Sandbox live adopted or cold-created for claim and, once its
// headless Service FQDN is known, sets ma.Status.Endpoint to the harness HTTP contract's
// task endpoint on that Sandbox (see pkg/harness's contract doc). Unlike
// KagentHarnessReconciler, this is only called once the claim itself is Ready — a claim
// with no adopted Sandbox yet has nothing to resolve.
func (r *SandboxReconciler) resolveEndpoint(ctx context.Context, ma *platformv1alpha1.ManagedAgent, claim *unstructured.Unstructured) error {
	sandboxName, ok := sandbox.ClaimSandboxName(claim)
	if !ok {
		return nil
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandboxName}, live); err != nil {
		return client.IgnoreNotFound(err)
	}

	fqdn, ok := sandbox.SandboxServiceFQDN(live)
	if !ok {
		return nil
	}
	ma.Status.Endpoint = fmt.Sprintf("http://%s:%d%s", fqdn, harness.Port, harness.TasksPath)
	return nil
}

func (r *SandboxReconciler) Teardown(ctx context.Context, ma *platformv1alpha1.ManagedAgent) error {
	if !ma.Spec.Sandbox.Enabled {
		return nil
	}

	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	claim.SetName(sandbox.ClaimName(ma))
	claim.SetNamespace(ma.Namespace)
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, claim)); err != nil {
		return err
	}

	if ma.Spec.Sandbox.WarmPool != "" {
		return nil
	}

	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	pool.SetName(sandbox.WarmPoolName(ma))
	pool.SetNamespace(ma.Namespace)
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, pool)); err != nil {
		return err
	}

	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	template.SetName(sandbox.TemplateName(ma))
	template.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, template))
}

func (r *SandboxReconciler) kagentNamespace() string {
	if r.KagentNamespace != "" {
		return r.KagentNamespace
	}
	return kagent.DefaultNamespace
}

func (r *SandboxReconciler) systemNamespace() string {
	if r.SystemNamespace != "" {
		return r.SystemNamespace
	}
	return defaultSystemNamespace
}

// defaultSystemNamespace is where this operator (and mockllm, in dev) is installed —
// matching hack/kind/bootstrap.sh's AGENTIDP_NAMESPACE convention. Becomes a Helm value
// once the chart lands (M11) rather than a hardcoded constant, matching kagent.DefaultNamespace's
// documented lifecycle.
const defaultSystemNamespace = "agentidp-system"
