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

// Package agentcard holds the pure functions behind M22's AgentCard: the risk score and the
// mapping from a projected AgentCard to the A2A discovery document the gateway serves.
// Everything that reads cluster state lives in internal/controller's AgentCardReconciler.
package agentcard

import "fmt"

// RiskInputs are the facts RiskScore needs, already resolved from cluster state.
type RiskInputs struct {
	Sandboxed          bool
	GuardrailPolicy    bool // a GuardrailPolicy resolves for the agent
	EgressDefaultAllow bool
	DLPOff             bool
	PromptInjectionOff bool
	PRCProvider        bool // any provider the agent may call is PRC-hosted
	OffPlatform        bool // an External agent: it runs, and holds what it is sent, elsewhere

	// TrailingUSD is spend over the last 24h; nil when metering is unavailable.
	TrailingUSD *float64
	// CostCeilingUSD is the agent's guardrails.costCeilingUSD; nil when unset.
	CostCeilingUSD *float64

	// RecentAnomalies counts the agent's behavioral anomalies (M24) in the trailing 24h.
	RecentAnomalies int
}

// Weights of each factor. Exposure factors sum to at most 85; velocity contributes at most 30.
const (
	weightNoSandbox           = 20
	weightOpenEgress          = 15
	weightNoDLP               = 15
	weightNoPromptInjection   = 10
	weightPRCProvider         = 10
	weightOffPlatform         = 15
	weightVelocityAtCeiling   = 30
	weightVelocityHalfCeiling = 15
	weightAnomalies           = 20
	maxRiskScore              = 100
)

// RiskScore is the v1 AgentCard risk score, 0–100, with one human-readable factor per point
// contribution.
//
// Exposure (0–85) scores declared configuration: no sandbox +20; no GuardrailPolicy or an
// egress default of allow +15; DLP off +15; prompt-injection scanning off +10; a PRC-hosted
// model provider +10; running off the platform (an External agent, whose sandbox and egress
// the platform cannot see, and which keeps whatever it is sent) +15. It scores what the agent is configured to have, not proof that each
// control is enforced for its harness type — that is the ManagedAgent's GuardrailReady and
// SandboxReady conditions.
//
// Velocity (0–30) compares trailing-24h spend with guardrails.costCeilingUSD: at or above the
// ceiling +30, at or above half +15. With no ceiling or no metering there is nothing to
// compare against, so velocity contributes 0.
//
// Behavior (M24): any behavioral anomaly in the trailing 24h (pkg/analytics) adds +20. The
// total is capped at 100. Guardrail verdict signals (blocks, holds, breaker trips) are still
// not scored: guardian's audit trail is log lines, not queryable per-agent rows.
func RiskScore(in RiskInputs) (int32, []string) {
	var score int32
	var factors []string
	add := func(weight int32, reason string) {
		score += weight
		factors = append(factors, fmt.Sprintf("%s (+%d)", reason, weight))
	}

	if !in.Sandboxed {
		add(weightNoSandbox, "harness not sandboxed")
	}
	switch {
	case !in.GuardrailPolicy:
		add(weightOpenEgress, "no guardrail policy")
	case in.EgressDefaultAllow:
		add(weightOpenEgress, "egress default allow")
	}
	if in.DLPOff {
		add(weightNoDLP, "DLP off")
	}
	if in.PromptInjectionOff {
		add(weightNoPromptInjection, "prompt-injection scanning off")
	}
	if in.PRCProvider {
		add(weightPRCProvider, "PRC-hosted model provider")
	}
	if in.OffPlatform {
		add(weightOffPlatform, "runs off the platform")
	}

	if in.TrailingUSD != nil && in.CostCeilingUSD != nil && *in.CostCeilingUSD > 0 {
		ratio := *in.TrailingUSD / *in.CostCeilingUSD
		switch {
		case ratio >= 1:
			add(weightVelocityAtCeiling, fmt.Sprintf("24h spend $%.2f at or above ceiling $%.2f",
				*in.TrailingUSD, *in.CostCeilingUSD))
		case ratio >= 0.5:
			add(weightVelocityHalfCeiling, fmt.Sprintf("24h spend $%.2f at or above half of ceiling $%.2f",
				*in.TrailingUSD, *in.CostCeilingUSD))
		}
	}
	if in.RecentAnomalies > 0 {
		add(weightAnomalies, fmt.Sprintf("%d behavioral anomalies in the last 24h", in.RecentAnomalies))
	}
	if score > maxRiskScore {
		score = maxRiskScore
	}
	return score, factors
}
