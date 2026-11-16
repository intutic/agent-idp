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
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// subConditionTypes are the sub-reconciler condition types the phase machine aggregates
// over (the six from LLD §2's pseudocode, minus telemetry which never blocks Ready).
// GatewayReady (M15) is deliberately excluded too, for now: it's an opt-in facet
// (disabled unless agentgateway.enabled) fronting an already-working direct endpoint —
// a gateway provisioning hiccup should not regress an otherwise-healthy agent to
// Provisioning, mirroring telemetry's own "a metering hiccup should not block" rationale.
// Revisit once the gateway is the ONLY invocation path (D14's end state) rather than an
// overlay on top of the direct endpoints facetHarness/facetSandbox already resolve.
var subConditionTypes = []string{
	platformv1beta1.ConditionModelReady,
	platformv1beta1.ConditionHarnessReady,
	platformv1beta1.ConditionSandboxReady,
	platformv1beta1.ConditionGuardrailReady,
	platformv1beta1.ConditionNetworkReady,
}

// requiredConditionTypes are the sub-reconciler conditions ma's Ready aggregates: for an External
// agent GatewayReady too, since the gateway is not an overlay on a working direct endpoint there
// but the agent's only path and only guard (a model client, with no endpoint, has no route).
func requiredConditionTypes(ma *platformv1beta1.ManagedAgent) []string {
	if isExternal(ma) && !isModelClient(ma) {
		return append(slices.Clone(subConditionTypes), platformv1beta1.ConditionGatewayReady)
	}
	return subConditionTypes
}

// allSubConditionsReady reports whether every condition ma's Ready aggregates is True.
func allSubConditionsReady(ma *platformv1beta1.ManagedAgent) bool {
	conditions := ma.Status.Conditions
	for _, t := range requiredConditionTypes(ma) {
		if !conditionTrue(conditions, t) {
			return false
		}
	}
	return true
}

// anySubConditionFailed reports whether any sub-reconciler condition is explicitly False
// (a real reconcile error) — as opposed to Unknown (a facet that has not reported yet),
// which does not fail the ManagedAgent, only keeps it Provisioning.
func anySubConditionFailed(ma *platformv1beta1.ManagedAgent) bool {
	conditions := ma.Status.Conditions
	for _, t := range requiredConditionTypes(ma) {
		if conditionStatus(conditions, t) == metav1.ConditionFalse {
			return true
		}
	}
	return false
}

// idleAfter is how long a Ready agent may go without activity before moving to Idle.
const idleAfter = 15 * time.Minute

// ActivityInfo carries the signal the phase machine needs to decide Ready<->Idle<->
// Hibernated transitions.
type ActivityInfo struct {
	// LastActivity is the most recent observed activity timestamp for this agent, if known.
	LastActivity *metav1.Time
}

// ActivityProvider supplies activity signals to the phase machine. The operator runs
// MeteringActivityProvider (activity_metering.go), which reads the agent's AgentSessions —
// usage heartbeats from LiteLLM and the router's last-activity stamp. NoopActivityProvider
// below is for tests and call sites that want an agent to stay Ready.
type ActivityProvider interface {
	Activity(ma *platformv1beta1.ManagedAgent) ActivityInfo
}

// NoopActivityProvider reports activity as "now" on every call, so an agent's phase never
// progresses past Ready to Idle/Hibernated.
type NoopActivityProvider struct{}

// Activity implements ActivityProvider.
func (NoopActivityProvider) Activity(_ *platformv1beta1.ManagedAgent) ActivityInfo {
	now := metav1.Now()
	return ActivityInfo{LastActivity: &now}
}

// computePhase is a pure function implementing the ManagedAgent lifecycle state machine
// (LLD §2):
//
//	Pending -> Provisioning -> Ready <-> Idle <-> Hibernated
//	   |            |            |
//	   +------------+--> Failed  +--> Terminating -> (deleted)
//
// It never touches cluster state, which keeps it table-testable without envtest. allReady
// and anyFailed are computed by the caller from the sub-reconciler conditions (see
// allSubConditionsReady/anySubConditionFailed) — mirroring the reconciler pseudocode's
// `if allReady(ma) { setPhase(phaseFromActivity(ma)) } else if anyFailed(ma) { setPhase(Failed) }`:
// when neither holds (still provisioning, no errors yet), the previous phase is retained.
func computePhase(prev platformv1beta1.Phase, deleting, allReady, anyFailed bool, activity ActivityInfo, ttlDeadline *metav1.Time, now time.Time) platformv1beta1.Phase {
	if deleting {
		return platformv1beta1.PhaseTerminating
	}

	if allReady {
		return phaseFromActivity(prev, activity, ttlDeadline, now)
	}
	if anyFailed {
		return platformv1beta1.PhaseFailed
	}

	// Still provisioning, no explicit failure yet: retain phase, defaulting an
	// unset/Pending/Failed phase forward to Provisioning so both a fresh agent and one
	// recovering from Failed advance once reconciliation has actually started, even
	// before every condition reaches True.
	if prev == "" || prev == platformv1beta1.PhasePending || prev == platformv1beta1.PhaseFailed {
		return platformv1beta1.PhaseProvisioning
	}
	return prev
}

// phaseFromActivity decides the Ready/Idle/Hibernated phase for an agent whose sub-
// conditions are all currently True.
func phaseFromActivity(prev platformv1beta1.Phase, activity ActivityInfo, ttlDeadline *metav1.Time, now time.Time) platformv1beta1.Phase {
	idle := activity.LastActivity != nil && now.Sub(activity.LastActivity.Time) > idleAfter

	switch prev {
	case platformv1beta1.PhaseHibernated:
		if !idle {
			return platformv1beta1.PhaseReady
		}
		return platformv1beta1.PhaseHibernated
	case platformv1beta1.PhaseIdle:
		if !idle {
			return platformv1beta1.PhaseReady
		}
		if ttlDeadline != nil && now.After(ttlDeadline.Time) {
			return platformv1beta1.PhaseHibernated
		}
		return platformv1beta1.PhaseIdle
	default:
		if idle {
			return platformv1beta1.PhaseIdle
		}
		return platformv1beta1.PhaseReady
	}
}
