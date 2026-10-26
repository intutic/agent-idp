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

package metering

import (
	"encoding/hex"
	"maps"
	"time"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering/callspan"
)

// Span attribute keys this mapper reads — verified live (Aug 2026) against a real captured
// "litellm_request" span from LiteLLM v1.97.0 (see the M9 e2e test's doc for how): the
// gen_ai.* names were right on the first guess, but the team/alias attributes are nested
// one level under a "metadata." prefix that isn't documented anywhere in the integration's
// source comments — every LiteLLM request-scoped field (auth, routing, cost breakdown) gets
// flattened onto the span as metadata.<field>, not top-level.
const (
	attrKeyInputTokens  = "gen_ai.usage.input_tokens"
	attrKeyOutputTokens = "gen_ai.usage.output_tokens"
	attrKeyTotalCost    = "gen_ai.cost.total_cost"
	// attrKeyTeamID/attrKeyKeyAlias are LiteLLM's own standard "who made this call"
	// attributes tied to the authenticating virtual key — team_id is the LiteLLM team
	// pkg/litellm.TeamID(tenant) created (M7, e.g. "tenant-acme"), and the key alias is
	// pkg/litellm.KeyAlias(namespace, name), i.e. our own ManagedAgent identity.
	attrKeyTeamID   = "metadata.user_api_key_team_id"
	attrKeyKeyAlias = "metadata.user_api_key_alias"
	// attrKeySessionID is M16/D17's per-session attribution attribute. NOT the same
	// flattening mechanism as attrKeyTeamID/attrKeyKeyAlias above: those are LiteLLM's own
	// standard fields, but a genuinely custom metadata field lands wholesale inside
	// "metadata.requester_metadata" as a Python dict repr() string ("{'session_id': 'x'}",
	// not JSON) — unusable without a fragile ad-hoc parser. spend_logs_metadata is the one
	// LiteLLM-documented custom-metadata field promoted to its own top-level span
	// attribute AS THE BARE VALUE ASSIGNED TO IT — guardian (see its litellmSessionMetadataKey
	// doc) assigns the raw session ID string there directly; an object value here would
	// ALSO come through stringified, so this field carries only the ID, nothing else.
	// Live-verified against LiteLLM v1.97.0 with a debug span-attribute dump (Aug 2026).
	// A per-session LiteLLM key (litellm.SessionKeyAlias) carries the session in
	// attrKeyKeyAlias instead; this is the fallback for the guardian-sidecar path.
	attrKeySessionID = "metadata.spend_logs_metadata"
)

// attrMap is a flattened view of an OTLP KeyValue list, keyed by attribute name. Span
// attributes take precedence over resource attributes with the same key when merged via
// mergeAttrs, matching normal OTel semantics (more specific scope wins).
type attrMap map[string]*commonv1.AnyValue

func toAttrMap(kvs []*commonv1.KeyValue) attrMap {
	m := make(attrMap, len(kvs))
	for _, kv := range kvs {
		m[kv.GetKey()] = kv.GetValue()
	}
	return m
}

func mergeAttrs(resourceAttrs, spanAttrs []*commonv1.KeyValue) attrMap {
	m := toAttrMap(resourceAttrs)
	maps.Copy(m, toAttrMap(spanAttrs))
	return m
}

func (m attrMap) str(key string) string {
	v := m[key]
	if v == nil {
		return ""
	}
	return v.GetStringValue()
}

// num reads an attribute that may have been encoded as either an int or a double —
// LiteLLM's own attribute-setting helper picks whichever Go type the underlying value
// naturally is, so callers can't assume one OTLP value kind over the other.
func (m attrMap) num(key string) (float64, bool) {
	v := m[key]
	if v == nil {
		return 0, false
	}
	switch v.Value.(type) {
	case *commonv1.AnyValue_IntValue:
		return float64(v.GetIntValue()), true
	case *commonv1.AnyValue_DoubleValue:
		return v.GetDoubleValue(), true
	default:
		return 0, false
	}
}

// MapSpan translates one OTLP span (plus its resource's attributes) into zero or more
// UsageEvents — one per meter the span actually reports a value for. A span with no
// recognized usage attributes at all (a non-LLM-request span LiteLLM's own
// instrumentation also emits, e.g. an internal proxy routing span) maps to no events,
// not an error: this is an expected, silent no-op case, not a malformed-input one.
func MapSpan(resourceAttrs []*commonv1.KeyValue, span *tracev1.Span) []UsageEvent {
	attrs := mergeAttrs(resourceAttrs, span.GetAttributes())

	traceID := hex.EncodeToString(span.GetTraceId())
	spanID := hex.EncodeToString(span.GetSpanId())
	ts := time.Unix(0, int64(span.GetEndTimeUnixNano())).UTC()
	if attrs.str(callspan.AttrMeter) == callspan.MeterVendorRequests {
		// An egress gateway's account of one request to a vendor: the request, and its bytes.
		base := UsageEvent{Timestamp: ts, Tenant: attrs.str(callspan.AttrTenant), Agent: attrs.str(callspan.AttrAgent),
			Session: attrs.str(callspan.AttrSession), Source: SourceEgress, TraceID: traceID, SpanID: spanID}
		requests, bytes := base, base
		requests.Meter, requests.Value = MeterVendorRequests, 1
		requests.IdempotencyKey = BuildSpanIdempotencyKey(traceID, spanID, MeterVendorRequests)
		bytes.Meter, bytes.IdempotencyKey = MeterVendorBytes, BuildSpanIdempotencyKey(traceID, spanID, MeterVendorBytes)
		bytes.Value, _ = attrs.num(callspan.AttrBytes)
		return []UsageEvent{requests, bytes}
	}
	if attrs.str(callspan.AttrMeter) == callspan.MeterA2ACalls {
		// The gateway's account of one call into an agent (pkg/metering/callspan).
		return []UsageEvent{{
			IdempotencyKey: BuildSpanIdempotencyKey(traceID, spanID, MeterA2ACalls), Timestamp: ts,
			Tenant: attrs.str(callspan.AttrTenant), Agent: attrs.str(callspan.AttrAgent), Session: attrs.str(callspan.AttrSession),
			Meter: MeterA2ACalls, Value: 1, Source: SourceGateway, TraceID: traceID, SpanID: spanID,
		}}
	}
	// Every meter records the Tenant's own name; LiteLLM knows it only as its team id.
	tenant := litellm.TenantFromTeamID(attrs.str(attrKeyTeamID))
	// A per-session virtual key's alias names both (litellm.SessionKeyAlias — the kagent 1.0
	// path, where nothing of ours is in the model call to carry a header); the guardian path
	// still writes the session into spend_logs_metadata.
	agent, session := litellm.SplitKeyAlias(attrs.str(attrKeyKeyAlias))
	if session == "" {
		session = attrs.str(attrKeySessionID)
	}

	var events []UsageEvent
	appendMeter := func(meter Meter, value float64) {
		events = append(events, UsageEvent{
			IdempotencyKey: BuildSpanIdempotencyKey(traceID, spanID, meter),
			Timestamp:      ts,
			Tenant:         tenant,
			Agent:          agent,
			Session:        session,
			Meter:          meter,
			Value:          value,
			Source:         SourceLiteLLM,
			TraceID:        traceID,
			SpanID:         spanID,
		})
	}

	if v, ok := attrs.num(attrKeyInputTokens); ok {
		appendMeter(MeterTokensIn, v)
	}
	if v, ok := attrs.num(attrKeyOutputTokens); ok {
		appendMeter(MeterTokensOut, v)
	}
	if v, ok := attrs.num(attrKeyTotalCost); ok {
		appendMeter(MeterUSDCost, v)
	}

	return events
}
