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

// Package metering maps OTel spans into UsageEvent rows and writes them to Postgres —
// the M9 metering pipeline: OTel Collector (LiteLLM's own spans) -> cmd/usage-ingest
// (this package) -> Postgres usage_events -> internal/controller's session-metering
// AgentSessionReconciler, which rolls per-agent sums up onto AgentSession.status.usage.
//
// Authority table (per the implementation plan's D4): LiteLLM's own spans are the
// authoritative source for tokens_in/tokens_out/usd_cost — LiteLLM is the system that
// actually holds the provider credentials and sees the real response usage payload.
// Guardian's own spans (once it emits any — it does not yet, see pkg/guardrails/
// intuticshim's doc) would be audit-only: recorded with SourceGuardian but never summed
// into billing, since guardian's own local cost estimate is deliberately a conservative
// safety-net independent of LiteLLM's more authoritative number (see intuticshim/cost.go's
// doc), not a second billing source. The operator's own sandbox_seconds/gpu_seconds
// heartbeats (SourceOperator) are computed directly by the session-metering controller
// from Kubernetes object state, not derived from any span at all.
package metering

import "time"

// Meter identifies one billable/observable quantity a UsageEvent reports.
type Meter string

const (
	MeterTokensIn       Meter = "tokens_in"
	MeterTokensOut      Meter = "tokens_out"
	MeterUSDCost        Meter = "usd_cost"
	MeterSandboxSeconds Meter = "sandbox_seconds"
	// MeterA2ACalls counts the A2A sends the gateway forwarded to an agent (pkg/metering/callspan).
	MeterA2ACalls Meter = "a2a_calls"
	// MeterVendorRequests and MeterVendorBytes count what a vendor-hosted model's egress gateway
	// relayed to the vendor (ManagedAgent model.backend Vendor): its requests, and the bytes both
	// ways. The vendor bills the tokens; these are the platform's own account of the traffic.
	MeterVendorRequests Meter = "vendor_requests"
	MeterVendorBytes    Meter = "vendor_bytes"
)

// Source identifies which system produced a UsageEvent — see the package doc's authority
// table for which sources are billing-authoritative for which meters.
type Source string

const (
	SourceLiteLLM  Source = "litellm"
	SourceGuardian Source = "guardian"
	SourceOperator Source = "operator"
	// SourceGateway is the gateway ext-proc, the one place every call into an agent crosses.
	SourceGateway Source = "gateway"
	// SourceEgress is a vendor-hosted model's egress gateway, the one way its sandbox reaches the
	// vendor.
	SourceEgress Source = "egress"
	// SourceMember is a member cluster's own report of a placed agent's usage there, written by
	// the hub's operator (pkg/metering/member.go). Never billing-authoritative: the hub cannot
	// check it, so it is summed apart and exported only as TelemetryPolicy's memberReported says.
	SourceMember Source = "member"
)

// UsageEvent is one metered observation — the row shape persisted into Postgres'
// usage_events table. Tenant/Agent are always populated (every request is attributed to
// some ManagedAgent); Session is empty unless the request carried a session identifier
// LiteLLM echoed back into span attributes.
// BillingAuthoritative reports whether a (meter, source) pair counts for billing — the
// authority table SumByAgent applies: tokens and cost from LiteLLM, sandbox_seconds from the
// operator, a2a_calls from the gateway, vendor_requests and vendor_bytes from the egress
// gateway. Guardian rows are an audit copy and never billed or
// exported.
func BillingAuthoritative(meter Meter, source Source) bool {
	switch meter {
	case MeterTokensIn, MeterTokensOut, MeterUSDCost:
		return source == SourceLiteLLM
	case MeterSandboxSeconds:
		return source == SourceOperator
	case MeterA2ACalls:
		return source == SourceGateway
	case MeterVendorRequests, MeterVendorBytes:
		return source == SourceEgress
	}
	return false
}

type UsageEvent struct {
	// IdempotencyKey is this event's dedup key (see BuildSpanIdempotencyKey) — the
	// database's PRIMARY KEY half alongside Timestamp, enforced via
	// INSERT ... ON CONFLICT DO NOTHING so a redelivered span (Collector retry, at-
	// least-once OTLP export) never double-counts.
	IdempotencyKey string
	Timestamp      time.Time
	Tenant         string
	Agent          string
	Session        string
	Meter          Meter
	Value          float64
	Source         Source
	TraceID        string
	SpanID         string
}
