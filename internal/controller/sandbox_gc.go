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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/sandbox"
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
// double-deleting a Pod mid-teardown. A "wedged expired Sandbox" detector (+ a Prometheus
// metric) is a documented follow-up once this operator has a metrics registry wired up —
// none of its controllers register custom metrics yet, so adding one just for this single
// counter would be premature.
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
	if err := s.Client.List(ctx, &pools, client.MatchingLabels{platformv1alpha1.LabelManaged: "true"}); err != nil {
		log.Error(err, "listing SandboxWarmPools")
		return
	}

	for _, pool := range pools.Items {
		agentName := pool.GetLabels()[platformv1alpha1.LabelAgent]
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
}

// namedAgent builds a throwaway ManagedAgent carrying just enough identity
// (namespace/name) for sandbox.TemplateName/WarmPoolName to derive the same deterministic
// names SandboxReconciler used to create these objects, without duplicating that naming
// convention here or re-fetching an object that may already be gone.
func namedAgent(namespace, name string) *platformv1alpha1.ManagedAgent {
	return &platformv1alpha1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

// isStaleAutoPool reports whether the auto-created pool for (namespace, agentName) should
// be removed: its ManagedAgent is gone, no longer wants sandboxing, or now names an
// explicit shared warm pool instead of relying on the auto-created one.
func (s *SandboxGCSweeper) isStaleAutoPool(ctx context.Context, namespace, agentName string) (bool, error) {
	ma := &platformv1alpha1.ManagedAgent{}
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agentName}, ma)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !ma.Spec.Sandbox.Enabled || ma.Spec.Sandbox.WarmPool != "", nil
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

	log.Info("deleted stale auto-created sandbox pool", "namespace", namespace, "agent", agentName)
}
