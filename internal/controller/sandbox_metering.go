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

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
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
// per-session claim that is Ready and not ended (its AgentSession names it), an agent-scoped
// claim that is Ready (session ""), and each Ready sandbox of a SandboxService (billed to its
// tenantRef, under the agent "ss-<namespace>-<service>", the sandbox as the session). Until 2026-09-25 the meter existed in the
// authority table and the rollups and nothing ever wrote it.
type SandboxMeter struct {
	Client client.Client
	Store  UsageInserter
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Substrate is Agent Substrate's API, for services on a sandbox class (nil without Substrate).
	Substrate ateapipb.ControlClient
	// Mapper resolves an external class's sandbox kind (nil: external services are not metered).
	Mapper meta.RESTMapper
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
	n, err := m.emitServices(ctx, bucket, minute)
	return count + n, err
}

// SandboxServiceMeterAgent is the agent a SandboxService's sandbox seconds are recorded under.
func SandboxServiceMeterAgent(namespace, service string) string {
	return "ss-" + namespace + "-" + service
}

// emitServices writes one row per Ready sandbox of every SandboxService.
func (m *SandboxMeter) emitServices(ctx context.Context, bucket time.Time, minute string) (int, error) {
	var services platformv1beta1.SandboxServiceList
	if err := m.Client.List(ctx, &services); err != nil {
		return 0, err
	}
	count := 0
	for i := range services.Items {
		ss := &services.Items[i]
		if sub, err := onSubstrate(ctx, m.Client, ss); err != nil {
			return count, err
		} else if sub {
			// One service's Substrate trouble must not cost the services after it their minute.
			n, err := m.emitActors(ctx, ss, bucket, minute)
			count += n
			if err != nil {
				logf.FromContext(ctx).Error(err, "Could not meter SandboxService on a sandbox class", "namespace", ss.Namespace, "name", ss.Name)
			}
			continue
		}
		// An external class's sandboxes are its provider's objects, ready by status.ready.
		if gvk, ok, err := externalSandboxKind(ctx, m.Client, m.Mapper, ss); err != nil {
			return count, err
		} else if ok {
			n, err := m.emitExternal(ctx, ss, gvk, bucket, minute)
			count += n
			if err != nil {
				logf.FromContext(ctx).Error(err, "Could not meter SandboxService on an external class", "namespace", ss.Namespace, "name", ss.Name)
			}
			continue
		}
		// A TrueForge service's sandboxes are claims; a Native service's are Sandboxes of its own.
		claims := &unstructured.UnstructuredList{}
		claims.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind("SandboxClaimList"))
		label := sandboxserver.LabelSandboxService
		if ss.Spec.Flavor == platformv1beta1.SandboxServiceFlavorNative {
			claims.SetGroupVersionKind(sandbox.SandboxGVK.GroupVersion().WithKind("SandboxList"))
			label = sandboxserver.LabelNativeSandbox
		}
		if err := m.Client.List(ctx, claims, client.InNamespace(ss.Namespace),
			client.MatchingLabels{label: ss.Name}); err != nil {
			return count, err
		}
		for j := range claims.Items {
			c := &claims.Items[j]
			if ready, _ := sandbox.ClaimReady(c); !ready || c.GetDeletionTimestamp() != nil {
				continue
			}
			if err := m.Store.Insert(ctx, metering.UsageEvent{
				IdempotencyKey: metering.BuildSessionMinuteIdempotencyKey(string(c.GetUID()), metering.MeterSandboxSeconds, minute),
				Timestamp:      bucket, Tenant: ss.Spec.TenantRef, Agent: SandboxServiceMeterAgent(ss.Namespace, ss.Name), Session: c.GetName(),
				Meter: metering.MeterSandboxSeconds, Value: sandboxMeteringInterval.Seconds(), Source: metering.SourceOperator,
			}); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}

// emitActors meters a service on a sandbox class: each of its actors running now (a suspended
// sandbox costs nothing to run). Substrate counts no actors by state, so they are listed.
func (m *SandboxMeter) emitActors(ctx context.Context, ss *platformv1beta1.SandboxService, bucket time.Time, minute string) (int, error) {
	if m.Substrate == nil {
		return 0, nil
	}
	actors, err := sandboxserver.ServiceActors(ctx, m.Substrate, ss.Namespace, ss.Name)
	if status.Code(err) == codes.NotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, a := range actors {
		if a.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
			continue
		}
		if err := m.Store.Insert(ctx, metering.UsageEvent{
			IdempotencyKey: metering.BuildSessionMinuteIdempotencyKey(a.GetMetadata().GetUid(), metering.MeterSandboxSeconds, minute),
			Timestamp:      bucket, Tenant: ss.Spec.TenantRef, Agent: SandboxServiceMeterAgent(ss.Namespace, ss.Name), Session: a.GetMetadata().GetName(),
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

// emitExternal meters a service on an external class: each of its sandboxes the provider reports ready.
func (m *SandboxMeter) emitExternal(ctx context.Context, ss *platformv1beta1.SandboxService, gvk schema.GroupVersionKind,
	bucket time.Time, minute string) (int, error) {
	items, err := externalSandboxes(ctx, m.Client, gvk, ss)
	if err != nil {
		return 0, err
	}
	count := 0
	for i := range items {
		sb := &items[i]
		if ready, _, _ := unstructured.NestedBool(sb.Object, "status", "ready"); !ready || sb.GetDeletionTimestamp() != nil {
			continue
		}
		if err := m.Store.Insert(ctx, metering.UsageEvent{
			IdempotencyKey: metering.BuildSessionMinuteIdempotencyKey(string(sb.GetUID()), metering.MeterSandboxSeconds, minute),
			Timestamp:      bucket, Tenant: ss.Spec.TenantRef, Agent: SandboxServiceMeterAgent(ss.Namespace, ss.Name), Session: sb.GetName(),
			Meter: metering.MeterSandboxSeconds, Value: sandboxMeteringInterval.Seconds(), Source: metering.SourceOperator,
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
