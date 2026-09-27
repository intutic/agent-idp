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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// defaultGCInterval is the implementation plan's 5-minute sweep cadence.
const defaultGCInterval = 5 * time.Minute

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch

// SandboxGCSweeper is a controller-runtime Runnable catching what standard Kubernetes
// owner-reference garbage collection cannot: auto-created per-agent SandboxTemplate/
// SandboxWarmPool objects (see SandboxReconciler.reconcileAutoPool) left behind after a
// ManagedAgent's spec.sandbox.warmPool is set (switching it from the cold-start fallback to
// a shared pool) or spec.sandbox.enabled is turned off. The owning ManagedAgent is still
// alive in both cases, so k8s's native GC (which only fires when the owner object itself is
// deleted) never touches them — only SandboxReconciler's Teardown does, and that only runs
// on ManagedAgent deletion, not on a mid-life mode switch.
//
// Deliberately does NOT touch Sandbox/SandboxClaim objects: agent-sandbox's own controller
// owns that lifecycle (claim expiry, cascade deletion), and racing it would risk
// double-deleting a Pod mid-teardown. It does watch that lifecycle: every sweep counts this
// operator's claims still present well past their shutdownTime (detectWedged →
// agentidp_sandbox_wedged_claims) so an agent-sandbox controller that stopped tearing claims
// down shows up on a dashboard instead of as sandboxes that never go away. Swept pools are
// counted too (agentidp_sandbox_stale_pools_swept_total).
type SandboxGCSweeper struct {
	Client   client.Client
	Interval time.Duration
}

var _ manager.Runnable = (*SandboxGCSweeper)(nil)

// Start implements manager.Runnable, sweeping every Interval (default defaultGCInterval)
// until ctx is cancelled.
func (s *SandboxGCSweeper) Start(ctx context.Context) error {
	interval := s.Interval
	if interval <= 0 {
		interval = defaultGCInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.sweep(ctx)
		}
	}
}

// sweep lists every auto-created SandboxTemplate/SandboxWarmPool (by naming convention —
// see sandbox.TemplateName/WarmPoolName) and deletes the pair for any ManagedAgent that no
// longer wants them: gone entirely, sandboxing turned off, or switched to a named shared
// pool. Errors are logged, not returned — one bad object must not stop the sweep of every
// other agent's stale pool, and this Runnable has no caller to propagate an error to anyway.
func (s *SandboxGCSweeper) sweep(ctx context.Context) {
	log := logf.FromContext(ctx).WithName("sandbox-gc")

	var pools unstructured.UnstructuredList
	pools.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK.GroupVersion().WithKind(sandbox.SandboxWarmPoolGVK.Kind + "List"))
	if err := s.Client.List(ctx, &pools, client.MatchingLabels{platformv1beta1.LabelManaged: "true"}); err != nil {
		log.Error(err, "listing SandboxWarmPools")
		return
	}

	for _, pool := range pools.Items {
		agentName := pool.GetLabels()[platformv1beta1.LabelAgent]
		if agentName == "" {
			continue // not one of ours (or predates the label), leave it alone
		}

		stale, err := s.isStaleAutoPool(ctx, pool.GetNamespace(), agentName)
		if err != nil {
			log.Error(err, "checking whether auto-created sandbox pool is stale",
				"namespace", pool.GetNamespace(), "agent", agentName)
			continue
		}
		if !stale {
			continue
		}

		s.deleteAutoPool(ctx, pool.GetNamespace(), agentName)
	}

	s.detectWedged(ctx)
}

// wedgedClaimGrace is how long past its lifecycle shutdownTime a claim may linger before it
// counts as wedged; agent-sandbox's own controller normally tears one down within seconds.
const wedgedClaimGrace = 5 * time.Minute

// detectWedged sets agentidp_sandbox_wedged_claims to the number of this operator's
// SandboxClaims (labelled platform.agentidp.io/agent) whose shutdownTime passed more than
// wedgedClaimGrace ago and that still exist, naming each in the log. Observation only — see
// the type doc for why it never deletes them.
func (s *SandboxGCSweeper) detectWedged(ctx context.Context) {
	log := logf.FromContext(ctx).WithName("sandbox-gc")
	var claims unstructured.UnstructuredList
	claims.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind(sandbox.SandboxClaimGVK.Kind + "List"))
	if err := s.Client.List(ctx, &claims, client.HasLabels{platformv1beta1.LabelAgent}); err != nil {
		if !meta.IsNoMatchError(err) {
			log.Error(err, "listing SandboxClaims")
		}
		return
	}
	now := time.Now()
	wedged := 0
	for i := range claims.Items {
		c := &claims.Items[i]
		shutdown, found, err := sandbox.ClaimShutdownTime(c)
		if err != nil || !found || !now.After(shutdown.Add(wedgedClaimGrace)) {
			continue
		}
		wedged++
		log.Info("SandboxClaim is still present well past its shutdownTime",
			"namespace", c.GetNamespace(), "claim", c.GetName(), "shutdownTime", shutdown.Format(time.RFC3339))
	}
	metricWedgedClaims.Set(float64(wedged))
}

// namedAgent builds a throwaway ManagedAgent carrying just enough identity
// (namespace/name) for sandbox.TemplateName/WarmPoolName to derive the same deterministic
// names SandboxReconciler used to create these objects, without duplicating that naming
// convention here or re-fetching an object that may already be gone.
func namedAgent(namespace, name string) *platformv1beta1.ManagedAgent {
	return &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

// isStaleAutoPool reports whether the auto-created pool for (namespace, agentName) should
// be removed: its ManagedAgent is gone, no longer wants sandboxing, or now names an
// explicit shared warm pool instead of relying on the auto-created one.
func (s *SandboxGCSweeper) isStaleAutoPool(ctx context.Context, namespace, agentName string) (bool, error) {
	ma := &platformv1beta1.ManagedAgent{}
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agentName}, ma)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !ma.Spec.Sandbox.IsEnabled() || ma.Spec.Sandbox.WarmPool != "", nil
}

func (s *SandboxGCSweeper) deleteAutoPool(ctx context.Context, namespace, agentName string) {
	log := logf.FromContext(ctx).WithName("sandbox-gc")
	ma := namedAgent(namespace, agentName)

	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	pool.SetName(sandbox.WarmPoolName(ma))
	pool.SetNamespace(namespace)
	if err := client.IgnoreNotFound(s.Client.Delete(ctx, pool)); err != nil {
		log.Error(err, "deleting stale auto-created SandboxWarmPool", "namespace", namespace, "agent", agentName)
	}

	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	template.SetName(sandbox.TemplateName(ma))
	template.SetNamespace(namespace)
	if err := client.IgnoreNotFound(s.Client.Delete(ctx, template)); err != nil {
		log.Error(err, "deleting stale auto-created SandboxTemplate", "namespace", namespace, "agent", agentName)
		return
	}

	metricStalePoolsSwept.Inc()
	log.Info("deleted stale auto-created sandbox pool", "namespace", namespace, "agent", agentName)
}
