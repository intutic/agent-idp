// Package metering is the usage store: usage_events (billing-authoritative token/cost rows
// mapped from LiteLLM spans, plus the operator's sandbox-second heartbeats), agent_anomalies
// (M24) and decision_logs (Slice G: every guardrail verdict that changed, blocked or held
// traffic, from the gateway hook and the guardians, kept for the agents whose TelemetryPolicy
// asks for it — see pkg/metering/decisionlog for the wire contract).
package metering
