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

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// sandboxMeteringInterval is how often SandboxMeter emits: one sandbox_seconds row per running
// sandbox per minute bucket. Minute buckets and BuildSessionMinuteIdempotencyKey make a
// retry, a restart or a leader change within the same minute a no-op, never a double count.
const sandboxMeteringInterval = time.Minute

// UsageInserter is what SandboxMeter needs from metering.Store.
type UsageInserter interface {
	Insert(ctx context.Context, e metering.UsageEvent) error
}

// SandboxMeter is the leader-elected Runnable that writes the operator's own meter,
// sandbox_seconds (metering.SourceOperator): 60 seconds per running sandbox per minute — a
// per-session claim that is Ready and not ended (its AgentSession names it), and an
// agent-scoped claim that is Ready (session ""). Until 2026-09-25 the meter existed in the
// authority table and the rollups and nothing ever wrote it.
type SandboxMeter struct {
	Client client.Client
	Store  UsageInserter
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// NeedLeaderElection keeps the meter on the leading replica only.
func (m *SandboxMeter) NeedLeaderElection() bool { return true }

// Start emits every sandboxMeteringInterval until ctx is done.
func (m *SandboxMeter) Start(ctx context.Context) error {
	ticker := time.NewTicker(sandboxMeteringInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if n, err := m.EmitOnce(ctx); err != nil {
				logf.FromContext(ctx).Error(err, "Could not meter running sandboxes")
			} else if n > 0 {
				logf.FromContext(ctx).V(1).Info("Metered running sandboxes", "rows", n)
			}
		}
	}
}

// EmitOnce writes one sandbox_seconds row per running sandbox for the current minute bucket
// and returns how many it wrote (idempotent within the bucket).
func (m *SandboxMeter) EmitOnce(ctx context.Context) (int, error) {
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	bucket := now.UTC().Truncate(time.Minute)
	minute := bucket.Format(time.RFC3339)
	count := 0

	var sessions platformv1beta1.AgentSessionList
	if err := m.Client.List(ctx, &sessions); err != nil {
		return 0, err
	}
	for i := range sessions.Items {
		s := &sessions.Items[i]
		if s.Status.EndedAt != nil || s.Status.SandboxClaimRef == "" || !conditionTrue(s.Status.Conditions, platformv1beta1.ConditionSandboxReady) {
			continue
		}
		tenant := m.tenantOf(ctx, s.Namespace, s.Spec.AgentRef)
		if err := m.Store.Insert(ctx, metering.UsageEvent{
			IdempotencyKey: metering.BuildSessionMinuteIdempotencyKey(string(s.UID), metering.MeterSandboxSeconds, minute),
			Timestamp:      bucket, Tenant: tenant, Agent: litellm.KeyAlias(s.Namespace, s.Spec.AgentRef), Session: s.Name,
			Meter: metering.MeterSandboxSeconds, Value: sandboxMeteringInterval.Seconds(), Source: metering.SourceOperator,
		}); err != nil {
			return count, err
		}
		count++
	}

	var agents platformv1beta1.ManagedAgentList
	if err := m.Client.List(ctx, &agents); err != nil {
		return count, err
	}
	for i := range agents.Items {
		ma := &agents.Items[i]
		if !ma.Spec.Sandbox.IsEnabled() || ma.Spec.Sandbox.SessionScoped() || ma.DeletionTimestamp != nil ||
			!conditionTrue(ma.Status.Conditions, platformv1beta1.ConditionSandboxReady) {
			continue
		}
		if err := m.Store.Insert(ctx, metering.UsageEvent{
			IdempotencyKey: metering.BuildSessionMinuteIdempotencyKey(string(ma.UID), metering.MeterSandboxSeconds, minute),
			Timestamp:      bucket, Tenant: ma.Spec.TenantRef, Agent: litellm.KeyAlias(ma.Namespace, ma.Name),
			Meter: metering.MeterSandboxSeconds, Value: sandboxMeteringInterval.Seconds(), Source: metering.SourceOperator,
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// tenantOf is the agent's spec.tenantRef, "" when the agent is gone.
func (m *SandboxMeter) tenantOf(ctx context.Context, namespace, agent string) string {
	ma := &platformv1beta1.ManagedAgent{}
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agent}, ma); err != nil {
		return ""
	}
	return ma.Spec.TenantRef
}
