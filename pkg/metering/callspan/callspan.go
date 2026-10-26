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

// Package callspan reports each A2A call the gateway forwards to an agent as one OTLP span,
// posted to usage-ingest's /v1/traces like LiteLLM's model-call spans, where
// pkg/metering.MapSpan meters it as one a2a_calls event. It is the one meter every agent has —
// an External agent's own model and tool calls happen off the platform, so the calls into it
// are what the platform can count.
package callspan

import (
	"crypto/rand"
	"log"
	"time"

	coltracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/intutic/agent-idp/pkg/metering/batchpost"
)

// The span's name and attributes: the contract between this package and pkg/metering.MapSpan.
const (
	SpanName = "agentidp.a2a.call"
	// AttrMeter names the meter the span reports; MeterA2ACalls is its value here.
	AttrMeter     = "agentidp.meter"
	MeterA2ACalls = "a2a_calls"
	// AttrAgent is the agent's metering key (pkg/litellm.KeyAlias), AttrTenant its tenantRef,
	// AttrSession the AgentSession the call belongs to, AttrCaller the verified caller.
	AttrAgent   = "agentidp.agent"
	AttrTenant  = "agentidp.tenant"
	AttrSession = "agentidp.session"
	AttrCaller  = "agentidp.caller"
	// AttrMethod is the A2A JSON-RPC method (message/send, SendStreamingMessage, ...).
	AttrMethod = "a2a.method"

	// A vendor-hosted model's egress gateway reports each request it relayed to the vendor as
	// one span: MeterVendorRequests, AttrVendor the vendor, AttrBytes the bytes both ways (which
	// pkg/metering.MapSpan meters as vendor_bytes too).
	VendorSpanName      = "agentidp.vendor.call"
	MeterVendorRequests = "vendor_requests"
	AttrVendor          = "agentidp.vendor"
	AttrBytes           = "agentidp.bytes"
)

// Call is one forwarded A2A send, or, with Vendor set, one request an egress gateway relayed to
// the vendor (Bytes both ways).
type Call struct {
	Time    time.Time
	Agent   string
	Tenant  string
	Session string
	Caller  string
	Method  string
	Vendor  string
	Bytes   int64
}

// Sink posts Calls without blocking the request path (pkg/metering/batchpost).
type Sink struct {
	posts *batchpost.Sink[Call]
}

// NewSink starts a Sink posting to url (usage-ingest's .../v1/traces).
func NewSink(url string) *Sink {
	return &Sink{posts: batchpost.New("callspan", url, func(batch []Call) ([]byte, string, error) {
		body, err := proto.Marshal(Encode(batch))
		return body, "application/x-protobuf", err
	})}
}

// Record queues c; never blocks.
func (s *Sink) Record(c Call) {
	if c.Time.IsZero() {
		c.Time = time.Now()
	}
	if !s.posts.Record(c) {
		log.Printf("callspan: queue full, dropping an a2a call of %s", c.Agent)
	}
}

// Close flushes what is queued and stops the poster.
func (s *Sink) Close() { s.posts.Close() }

// Encode renders calls as one OTLP export: one span each, with a fresh trace and span id, so
// usage-ingest's idempotency key (trace, span, meter) counts each call exactly once however
// often the batch is retried.
func Encode(calls []Call) *coltracev1.ExportTraceServiceRequest {
	spans := make([]*tracev1.Span, 0, len(calls))
	for _, c := range calls {
		ts := uint64(c.Time.UnixNano()) //nolint:gosec // a wall-clock time is positive
		name, meter, kind := SpanName, MeterA2ACalls, tracev1.Span_SPAN_KIND_SERVER
		if c.Vendor != "" {
			name, meter, kind = VendorSpanName, MeterVendorRequests, tracev1.Span_SPAN_KIND_CLIENT
		}
		attrs := []*commonv1.KeyValue{
			str(AttrMeter, meter), str(AttrAgent, c.Agent), str(AttrTenant, c.Tenant),
			str(AttrSession, c.Session), str(AttrCaller, c.Caller), str(AttrMethod, c.Method),
		}
		if c.Vendor != "" {
			attrs = append(attrs, str(AttrVendor, c.Vendor),
				&commonv1.KeyValue{Key: AttrBytes, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: c.Bytes}}})
		}
		spans = append(spans, &tracev1.Span{
			TraceId: randomID(16), SpanId: randomID(8), Name: name, Kind: kind,
			StartTimeUnixNano: ts, EndTimeUnixNano: ts, Attributes: attrs,
		})
	}
	return &coltracev1.ExportTraceServiceRequest{ResourceSpans: []*tracev1.ResourceSpans{{
		Resource:   &resourcev1.Resource{Attributes: []*commonv1.KeyValue{str("service.name", "agentidp-gateway")}},
		ScopeSpans: []*tracev1.ScopeSpans{{Scope: &commonv1.InstrumentationScope{Name: "agentidp.io/gateway-extproc"}, Spans: spans}},
	}}}
}

func str(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}}}
}

func randomID(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}
