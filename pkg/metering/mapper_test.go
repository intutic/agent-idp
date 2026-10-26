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
	"slices"
	"testing"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/intutic/agent-idp/pkg/metering/callspan"
)

func strKV(k, v string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: k, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: v}}}
}

func intKV(k string, v int64) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: k, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: v}}}
}

func doubleKV(k string, v float64) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: k, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_DoubleValue{DoubleValue: v}}}
}

func meters(events []UsageEvent) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, string(e.Meter))
	}
	slices.Sort(out)
	return out
}

func TestMapSpan_FullLLMRequestSpan(t *testing.T) {
	resourceAttrs := []*commonv1.KeyValue{
		strKV("service.name", "litellm"),
	}
	span := &tracev1.Span{
		TraceId:         []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
		SpanId:          []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x22},
		EndTimeUnixNano: 1_700_000_000_000_000_000,
		Attributes: []*commonv1.KeyValue{
			intKV(attrKeyInputTokens, 128),
			intKV(attrKeyOutputTokens, 64),
			doubleKV(attrKeyTotalCost, 0.0042),
			strKV(attrKeyTeamID, "tenant-acme"),
			strKV(attrKeyKeyAlias, "ma-default-my-agent"),
		},
	}

	events := MapSpan(resourceAttrs, span)

	if got, want := meters(events), []string{"tokens_in", "tokens_out", "usd_cost"}; !equalStrings(got, want) {
		t.Fatalf("meters = %v, want %v", got, want)
	}
	for _, e := range events {
		if e.Tenant != "acme" {
			t.Errorf("event %s: Tenant = %q, want the Tenant's own name %q, not LiteLLM's team id", e.Meter, e.Tenant, "acme")
		}
		if e.Agent != "ma-default-my-agent" {
			t.Errorf("event %s: Agent = %q, want %q", e.Meter, e.Agent, "ma-default-my-agent")
		}
		if e.Source != SourceLiteLLM {
			t.Errorf("event %s: Source = %q, want %q", e.Meter, e.Source, SourceLiteLLM)
		}
		if e.TraceID != "0102030405060708090a0b0c0d0e0f10" {
			t.Errorf("event %s: TraceID = %q", e.Meter, e.TraceID)
		}
		if e.SpanID != "aabbccddeeff1122" {
			t.Errorf("event %s: SpanID = %q", e.Meter, e.SpanID)
		}
	}
}

func TestMapSpan_ExtractsSessionAttribute(t *testing.T) {
	span := &tracev1.Span{
		TraceId: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanId:  []byte{1, 2, 3, 4, 5, 6, 7, 8},
		Attributes: []*commonv1.KeyValue{
			intKV(attrKeyInputTokens, 10),
			strKV(attrKeySessionID, "my-agent-session-abc123"),
		},
	}

	events := MapSpan(nil, span)

	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Session != "my-agent-session-abc123" {
		t.Errorf("Session = %q, want %q", events[0].Session, "my-agent-session-abc123")
	}
}

func TestMapSpan_SessionEmptyWhenAttributeAbsent(t *testing.T) {
	span := &tracev1.Span{
		TraceId:    []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanId:     []byte{1, 2, 3, 4, 5, 6, 7, 8},
		Attributes: []*commonv1.KeyValue{intKV(attrKeyInputTokens, 10)},
	}

	events := MapSpan(nil, span)

	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Session != "" {
		t.Errorf("Session = %q, want empty when no session-carrying request minted one", events[0].Session)
	}
}

func TestMapSpan_IdempotencyKeyDistinctPerMeter(t *testing.T) {
	span := &tracev1.Span{
		TraceId: []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
		SpanId:  []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x22},
		Attributes: []*commonv1.KeyValue{
			intKV(attrKeyInputTokens, 1),
			intKV(attrKeyOutputTokens, 1),
		},
	}

	events := MapSpan(nil, span)
	if len(events) != 2 {
		t.Fatalf("len(events) = %d, want 2", len(events))
	}
	if events[0].IdempotencyKey == events[1].IdempotencyKey {
		t.Fatalf("both events share idempotency key %q — a second meter on the same span would collide and be dropped", events[0].IdempotencyKey)
	}
}

func TestMapSpan_NonLLMSpanProducesNoEvents(t *testing.T) {
	span := &tracev1.Span{
		TraceId: []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
		SpanId:  []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x22},
		Name:    "internal.router.select",
		Attributes: []*commonv1.KeyValue{
			strKV("some.unrelated.attribute", "value"),
		},
	}

	events := MapSpan(nil, span)
	if len(events) != 0 {
		t.Fatalf("len(events) = %d, want 0 for a span with no recognized usage attributes", len(events))
	}
}

func TestMapSpan_SpanAttributeOverridesResourceAttribute(t *testing.T) {
	resourceAttrs := []*commonv1.KeyValue{
		strKV(attrKeyTeamID, "resource-level-tenant"),
	}
	span := &tracev1.Span{
		TraceId: []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
		SpanId:  []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x22},
		Attributes: []*commonv1.KeyValue{
			intKV(attrKeyInputTokens, 1),
			strKV(attrKeyTeamID, "span-level-tenant"),
		},
	}

	events := MapSpan(resourceAttrs, span)
	if len(events) != 1 || events[0].Tenant != "span-level-tenant" {
		t.Fatalf("events = %+v, want single event with Tenant=span-level-tenant", events)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestMapSpan_SessionFromKeyAlias(t *testing.T) {
	attrs := []*commonv1.KeyValue{
		{Key: "metadata.user_api_key_team_id", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "tenant-acme"}}},
		{Key: "metadata.user_api_key_alias", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "ma-team-a-planner+planner-session-1"}}},
		{Key: "gen_ai.usage.input_tokens", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: 12}}},
	}
	events := MapSpan(nil, &tracev1.Span{TraceId: []byte("trace-1234567890"), SpanId: []byte("span1234"), Attributes: attrs})
	if len(events) != 1 {
		t.Fatalf("events = %d", len(events))
	}
	if events[0].Agent != "ma-team-a-planner" || events[0].Session != "planner-session-1" || events[0].Tenant != "acme" {
		t.Errorf("a per-session key alias attributes agent and session: %+v", events[0])
	}
}

func TestMapSpan_AVendorCallIsARequestAndItsBytes(t *testing.T) {
	req := callspan.Encode([]callspan.Call{{Agent: "ma-ns-a", Tenant: "t1", Vendor: "anthropic", Bytes: 1234}})
	span := req.ResourceSpans[0].ScopeSpans[0].Spans[0]
	events := MapSpan(req.ResourceSpans[0].Resource.Attributes, span)
	if len(events) != 2 {
		t.Fatalf("events %+v", events)
	}
	got := map[Meter]float64{}
	for _, e := range events {
		if e.Source != SourceEgress || e.Agent != "ma-ns-a" || e.Tenant != "t1" {
			t.Errorf("event %+v", e)
		}
		got[e.Meter] = e.Value
	}
	if got[MeterVendorRequests] != 1 || got[MeterVendorBytes] != 1234 {
		t.Errorf("meters %v", got)
	}
	if events[0].IdempotencyKey == events[1].IdempotencyKey {
		t.Error("the two meters share an idempotency key")
	}
	if !BillingAuthoritative(MeterVendorBytes, SourceEgress) || BillingAuthoritative(MeterVendorBytes, SourceGuardian) {
		t.Error("vendor meters count from the egress gateway only")
	}
}
