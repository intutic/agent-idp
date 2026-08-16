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

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// MeteringActivityProvider is the M9 real ActivityProvider: it reads
// AgentSession.status.usage.lastEventTime (kept fresh by AgentSessionReconciler's heartbeat)
// for every AgentSession belonging to a ManagedAgent, and reports the most recent one as
// that agent's activity signal — unblocking the phase machine's Ready<->Idle<->Hibernated
// transitions (see phase.go), which before M9 had no real trigger at all.
//
// SCOPE NOTE (see AgentSessionReconciler's doc for the full version): nothing in this
// codebase creates AgentSession objects yet. Until something does, ListByAgentRef always
// returns zero items, LastActivity is always nil, and computePhase's `idle` check is always
// false — i.e. this provider currently behaves identically to NoopActivityProvider in
// effect (an agent never goes Idle), but for a different, honest reason: no observed
// activity, not "activity observed right now". It activates automatically, with no further
// wiring, whenever AgentSession creation is added.
type MeteringActivityProvider struct {
	Client client.Client
}

// Activity implements ActivityProvider.
func (p *MeteringActivityProvider) Activity(ma *platformv1alpha1.ManagedAgent) ActivityInfo {
	ctx := context.Background()

	var sessions platformv1alpha1.AgentSessionList
	if err := p.Client.List(ctx, &sessions,
		client.InNamespace(ma.Namespace),
		client.MatchingFields{IndexAgentSessionByAgentRef: ma.Name},
	); err != nil {
		logf.FromContext(ctx).Error(err, "MeteringActivityProvider: listing AgentSessions", "managedAgent", ma.Name)
		return ActivityInfo{}
	}

	var latest *metav1.Time
	for i := range sessions.Items {
		t := sessions.Items[i].Status.Usage.LastEventTime
		if t == nil {
			continue
		}
		if latest == nil || t.After(latest.Time) {
			latest = t
		}
	}
	return ActivityInfo{LastActivity: latest}
}
