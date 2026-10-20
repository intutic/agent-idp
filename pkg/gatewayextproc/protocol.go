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

package gatewayextproc

import (
	"strconv"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocmodev3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
)

// parseAgentPath extracts (namespace, name) from a ":path" header value shaped like
// pkg/gateway.AgentPath ("/a2a/<namespace>/<name>", possibly with a trailing "/..." suffix
// for the JSON-RPC POST path or a ".well-known/..." card-fetch suffix) — ok is false for
// any path that doesn't match this exact shape (e.g. an MCP route, or something
// agentgateway proxies internally that never went through pkg/gateway's builders).
func parseAgentPath(path string) (namespace, name string, ok bool) {
	if !strings.HasPrefix(path, agentPathPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, agentPathPrefix)
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// headerValue looks up name (case-insensitive per HTTP semantics; ext_proc always sends
// lower-cased keys per HttpHeaders' own doc, but this normalizes defensively) in h.
func headerValue(h *extprocv3.HttpHeaders, name string) string {
	if h == nil || h.Headers == nil {
		return ""
	}
	for _, kv := range h.Headers.Headers {
		if strings.EqualFold(kv.Key, name) {
			if kv.Value != "" {
				return kv.Value
			}
			return string(kv.RawValue)
		}
	}
	return ""
}

// continueHeaders is the request_headers-phase response: always CONTINUE (this hook makes
// its decision at the body phase, once the payload guardrails actually need is available).
func continueHeaders() *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{}},
	}
}

// continueHeadersBufferingResponse is continueHeaders plus a per-request mode override asking
// the gateway to buffer the RESPONSE body and send it to this hook (the chart's default
// response mode is None so server-sent events stream through; a client that did not ask for
// SSE gets its reply scanned instead). Needs allowModeOverride on the AgentgatewayPolicy.
//
// The override is a whole ProcessingMode, not a delta: body modes have no "keep the
// configured value" (NONE is 0), so leaving RequestBodyMode unset turned the request body
// phase OFF — the session broker never ran and every session-routed call was answered 400 by
// the router. Found live in the first A3 lane. Every field is therefore spelled out to match
// the chart's processingOptions, with only the response body mode changed.
func continueHeadersBufferingResponse() *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{}},
		ModeOverride: &extprocmodev3.ProcessingMode{
			RequestHeaderMode:   extprocmodev3.ProcessingMode_SEND,
			ResponseHeaderMode:  extprocmodev3.ProcessingMode_SKIP,
			RequestBodyMode:     extprocmodev3.ProcessingMode_BUFFERED,
			ResponseBodyMode:    extprocmodev3.ProcessingMode_BUFFERED,
			RequestTrailerMode:  extprocmodev3.ProcessingMode_SKIP,
			ResponseTrailerMode: extprocmodev3.ProcessingMode_SKIP,
		},
	}
}

// continueBody is the request_body-phase allow response. newBody, when non-nil, replaces
// the request body (an ENHANCE verdict's redacted payload); nil forwards the original body
// unchanged. headers are key/value pairs (an odd trailing key is ignored); every pair with a
// non-empty key additionally sets that request header (the M15 session broker's
// x-agentidp-session and M5b's x-agentidp-agent — see session.go) — header mutations take
// effect on a buffered body response per CommonResponse's own doc.
//
// Found live (Aug 2026): a body mutation alone isn't enough — agentgateway rejects it with
// "content-length mismatch" unless content-length is explicitly overwritten to match
// newBody's length, since the original request's header still reflects the pre-redaction
// size. The response-body phase (continueResponseBody) doesn't need this: harness-echo's
// plain http.ResponseWriter never sets an explicit Content-Length, so nothing to reconcile
// there — but any future response backend that does would hit the identical failure mode.
func continueBody(newBody []byte, headers ...string) *extprocv3.ProcessingResponse {
	body := &extprocv3.BodyResponse{}
	anyHeader := false
	for i := 0; i+1 < len(headers); i += 2 {
		anyHeader = anyHeader || headers[i] != ""
	}
	if newBody != nil || anyHeader {
		common := &extprocv3.CommonResponse{Status: extprocv3.CommonResponse_CONTINUE_AND_REPLACE}
		var setHeaders []*corev3.HeaderValueOption
		if newBody != nil {
			common.BodyMutation = &extprocv3.BodyMutation{Mutation: &extprocv3.BodyMutation_Body{Body: newBody}}
			setHeaders = append(setHeaders, &corev3.HeaderValueOption{
				Header: &corev3.HeaderValue{Key: "content-length", Value: strconv.Itoa(len(newBody))},
			})
		}
		for i := 0; i+1 < len(headers); i += 2 {
			if headers[i] == "" {
				continue
			}
			setHeaders = append(setHeaders, &corev3.HeaderValueOption{
				Header: &corev3.HeaderValue{Key: headers[i], Value: headers[i+1]},
			})
		}
		if len(setHeaders) > 0 {
			common.HeaderMutation = &extprocv3.HeaderMutation{SetHeaders: setHeaders}
		}
		body.Response = common
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: body}}
}

// continueResponseBody is the response_body-phase allow response, optionally replacing the
// body (the M15 session broker's contextId injection — see session.go).
func continueResponseBody(newBody []byte) *extprocv3.ProcessingResponse {
	body := &extprocv3.BodyResponse{}
	if newBody != nil {
		body.Response = &extprocv3.CommonResponse{
			Status:       extprocv3.CommonResponse_CONTINUE_AND_REPLACE,
			BodyMutation: &extprocv3.BodyMutation{Mutation: &extprocv3.BodyMutation_Body{Body: newBody}},
		}
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: body}}
}

// blockResponse resolves a HIJACK/KILL/HOLD verdict to an immediate 403, per this
// package's fail-open doc — everything BUT the guardrail-evaluated request/response phases
// still passes through; only a verdict this package actually computed can block.
func blockResponse(reason string) *extprocv3.ProcessingResponse {
	if reason == "" {
		reason = "request blocked by guardrail policy"
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status:  &typev3.HttpStatus{Code: typev3.StatusCode_Forbidden},
				Body:    []byte(reason),
				Details: "agentidp-gatewayextproc",
			},
		},
	}
}

// resumingResponse answers a request for an agent whose sandbox is resuming from
// hibernation: 503 with Retry-After, a JSON-RPC error body (the id is unknown at the headers
// phase), so an A2A client retries the same message once the sandbox is Ready.
func resumingResponse() *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status: &typev3.HttpStatus{Code: typev3.StatusCode_ServiceUnavailable},
				Headers: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
					{Header: &corev3.HeaderValue{Key: "retry-after", RawValue: []byte("5")}},
					{Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte("application/json")}},
				}},
				Body:    jsonRPCErrorBody(nil, "agent is resuming from hibernation; retry after a few seconds"),
				Details: "agentidp-gatewayextproc",
			},
		},
	}
}

// passthroughFor returns the phase-matching empty (CONTINUE) response for any
// ProcessingRequest phase neither this hook's guardrail check nor its session broker acts
// on — response headers and trailers (response_body is handled explicitly by Process/
// handleResponseBody, for the session broker's contextId injection — see session.go).
// ext_proc requires a phase-matching response type for every request phase; sending the
// wrong oneof variant is a protocol violation, not merely ignored.
func passthroughFor(req *extprocv3.ProcessingRequest) *extprocv3.ProcessingResponse {
	switch req.Request.(type) {
	case *extprocv3.ProcessingRequest_ResponseHeaders:
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseHeaders{ResponseHeaders: &extprocv3.HeadersResponse{}}}
	case *extprocv3.ProcessingRequest_RequestTrailers:
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestTrailers{RequestTrailers: &extprocv3.TrailersResponse{}}}
	case *extprocv3.ProcessingRequest_ResponseTrailers:
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseTrailers{ResponseTrailers: &extprocv3.TrailersResponse{}}}
	default:
		// RequestHeaders/RequestBody/ResponseBody are handled by Process's own switch
		// before reaching here; an unset/unknown oneof falls back to an empty
		// request_body CONTINUE rather than panicking on a nil type assertion.
		return continueBody(nil, "", "")
	}
}

// VerdictCallerRefused is the decision logged when a request continues a conversation, or
// calls a task, that another caller opened.
const VerdictCallerRefused = "CALLER_REFUSED"

// forbiddenResponse refuses a request with 403 and a JSON-RPC error saying why (the request id
// is not echoed: the refusal is the gateway's, not the agent's).
func forbiddenResponse(reason string) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status: &typev3.HttpStatus{Code: typev3.StatusCode_Forbidden},
				Headers: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
					{Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte("application/json")}},
				}},
				Body:    jsonRPCErrorBody(nil, reason),
				Details: "agentidp-gatewayextproc",
			},
		},
	}
}

// stripCallerHeaders removes, from the request a request_headers-phase response continues, the
// caller's Authorization and every x-agentidp-* header the caller sent (headers): the platform
// sets those itself, for its own upstreams only.
func stripCallerHeaders(resp *extprocv3.ProcessingResponse, headers *extprocv3.HttpHeaders) {
	remove := []string{"authorization"}
	if headers != nil && headers.Headers != nil {
		for _, kv := range headers.Headers.Headers {
			if name := strings.ToLower(kv.Key); strings.HasPrefix(name, platformHeaderPrefix) {
				remove = append(remove, name)
			}
		}
	}
	r, ok := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders)
	if !ok {
		return
	}
	if r.RequestHeaders.Response == nil {
		r.RequestHeaders.Response = &extprocv3.CommonResponse{}
	}
	common := r.RequestHeaders.Response
	if common.HeaderMutation == nil {
		common.HeaderMutation = &extprocv3.HeaderMutation{}
	}
	common.HeaderMutation.RemoveHeaders = append(common.HeaderMutation.RemoveHeaders, remove...)
}

// platformHeaderPrefix marks the headers the platform sets on requests to its own upstreams.
const platformHeaderPrefix = "x-agentidp-"

// callerFrom reads the identity agentgateway verified from a request's metadataContext
// (MetadataNamespace's "issuer" and "subject"). ok is false when there is none: no JWT policy
// on the route, or an anonymous request (a card fetch).
func callerFrom(md *corev3.Metadata) (Caller, bool) {
	ns := md.GetFilterMetadata()[MetadataNamespace]
	if ns == nil {
		return Caller{}, false
	}
	c := Caller{Issuer: ns.GetFields()["issuer"].GetStringValue(), Subject: ns.GetFields()["subject"].GetStringValue()}
	return c, !c.IsZero()
}
