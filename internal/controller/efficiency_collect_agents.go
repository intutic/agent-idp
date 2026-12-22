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
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// efficiencyActivityWidth is how long one call counts as use. By the hour, a call an hour would look
// like constant use.
const efficiencyActivityWidth = 5 * time.Minute

// collectAgents judges every ManagedAgent that has a sandbox.
func (e *EfficiencyEvaluator) collectAgents(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	var agents platformv1beta1.ManagedAgentList
	if err := e.Client.List(ctx, &agents); err != nil {
		return nil, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	var sessions platformv1beta1.AgentSessionList
	if err := e.Client.List(ctx, &sessions); err != nil {
		return nil, fmt.Errorf("listing AgentSessions: %w", err)
	}
	live := map[client.ObjectKey]int{}
	for i := range sessions.Items {
		if as := &sessions.Items[i]; as.Status.EndedAt == nil && as.DeletionTimestamp == nil {
			live[client.ObjectKey{Namespace: as.Namespace, Name: as.Spec.AgentRef}]++
		}
	}

	var failed *sourceError
	out := make([]targetResult, 0, len(agents.Items))
	for i := range agents.Items {
		ma := &agents.Items[i]
		if ma.DeletionTimestamp != nil {
			continue
		}
		if !ma.Spec.Sandbox.IsEnabled() {
			// Opted out in this copy only: that removes the report from when it had a sandbox.
			metav1.SetMetaDataAnnotation(&ma.ObjectMeta, platformv1beta1.AnnotationEfficiency, "ignore")
		}
		if ma.Annotations[platformv1beta1.AnnotationEfficiency] == "ignore" {
			out = append(out, targetResult{owner: ma})
			continue
		}
		o := efficiency.AgentObservation{
			ReadyFor:     s.readyFor(ma.Status.Conditions),
			TTLSeconds:   ma.Spec.Sandbox.TTLSeconds,
			WarmReplicas: ma.Spec.Sandbox.WarmReplicas,
			Cost:         s.costOf(s.podsOf(platformv1beta1.LabelAgent, ma)),
		}
		if o.TTLSeconds == 0 {
			o.TTLSeconds = int32(defaultSandboxTTL / time.Second)
		}
		if e.Usage != nil && failed == nil {
			if err := e.observeUsage(ctx, s, ma, live[client.ObjectKeyFromObject(ma)], &o); err != nil {
				failed = &sourceError{"Postgres", err}
			}
		}
		findings, reason := efficiency.AgentFindings(o, s.windows)
		out = append(out, targetResult{owner: ma, findings: findings, reason: reason, cost: o.Cost})
	}
	if failed != nil {
		return out, failed
	}
	return out, nil
}

// observeUsage fills in what the usage store recorded about ma, which has live sessions now.
// shortcut: two store reads per sandboxed agent per cycle, one grouped query when a cluster passes about 500 sandboxed agents
func (e *EfficiencyEvaluator) observeUsage(ctx context.Context, s *evalSnapshot, ma *platformv1beta1.ManagedAgent, live int, o *efficiency.AgentObservation) error {
	alias := litellm.KeyAlias(ma.Namespace, ma.Name)
	usage, err := askSource(ctx, func(ctx context.Context, window time.Duration) (metering.AgentUsage, error) {
		return e.Usage.SumByAgentSince(ctx, alias, s.now.Add(-window))
	}, s.windows.Sizing)
	if err != nil {
		return err
	}
	buckets, err := askSource(ctx, func(ctx context.Context, window time.Duration) ([]metering.Bucket, error) {
		return e.Usage.Buckets(ctx, alias, s.now.Add(-window), s.now, efficiencyActivityWidth)
	}, s.windows.Sizing)
	if err != nil {
		return err
	}
	active := 0
	for _, b := range buckets {
		if b.Calls > 0 {
			active++
		}
	}
	o.RunningHours = efficiency.Known(float64(usage.SandboxSeconds) / 3600)
	o.ActiveHours = efficiency.Known(float64(active) * efficiencyActivityWidth.Hours())
	o.SessionsSeen = efficiency.Known(float64(live + min(active, 1)))
	return nil
}
