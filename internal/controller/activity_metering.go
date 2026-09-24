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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// MeteringActivityProvider is the M9 real ActivityProvider: it reads
// AgentSession.status.usage.lastEventTime (kept fresh by AgentSessionReconciler's heartbeat)
// for every AgentSession belonging to a ManagedAgent, and reports the most recent one as
// that agent's activity signal — unblocking the phase machine's Ready<->Idle<->Hibernated
// transitions (see phase.go), which before M9 had no real trigger at all.
//
// This provider went from forward-compatible to load-bearing across two milestones: M15's
// gateway session broker (pkg/gatewayextproc) is the first thing in this codebase that
// actually creates AgentSession objects; M16/D17's session-attribution wiring (see
// AgentSessionReconciler's doc) is what makes their status.usage.lastEventTime real instead
// of always-empty. Both landed live-verified — see pkg/metering/mapper.go's
// attrKeySessionID doc for the LiteLLM attribution path this provider's signal ultimately
// depends on.
type MeteringActivityProvider struct {
	Client client.Client
}

// Activity implements ActivityProvider.
func (p *MeteringActivityProvider) Activity(ma *platformv1beta1.ManagedAgent) ActivityInfo {
	ctx := context.Background()

	var sessions platformv1beta1.AgentSessionList
	if err := p.Client.List(ctx, &sessions,
		client.InNamespace(ma.Namespace),
		client.MatchingFields{IndexAgentSessionByAgentRef: ma.Name},
	); err != nil {
		logf.FromContext(ctx).Error(err, "MeteringActivityProvider: listing AgentSessions", "managedAgent", ma.Name)
		return ActivityInfo{}
	}

	var latest *metav1.Time
	for i := range sessions.Items {
		// Metered model calls and routed turns alike (sessionLastActivity): a session that
		// talks without reaching the model is still activity for the agent's phase machine.
		t := sessionLastActivity(&sessions.Items[i])
		if t == nil {
			continue
		}
		if latest == nil || t.After(latest.Time) {
			latest = &metav1.Time{Time: *t}
		}
	}
	return ActivityInfo{LastActivity: latest}
}
