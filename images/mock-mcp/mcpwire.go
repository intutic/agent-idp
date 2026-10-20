// MCP over Streamable HTTP, dual-era: the stateless 2026-07-28 revision and the handshake-based
// revisions before it (2025-11-25 back to 2025-03-26), served side by side on one endpoint.
//
// This file is kept byte-identical in cmd/memory-mcp and images/mock-mcp, two Go modules that
// share no code; hack/check-mcp-wire-sync.sh (make verify-generate) fails when they differ.
//
// The era is the client's choice, request by request:
//   - a request whose params._meta carries io.modelcontextprotocol/protocolVersion is modern. It is
//     served statelessly, its MCP-Protocol-Version, Mcp-Method and (tools/call) Mcp-Name headers
//     must match the body (400, -32020 HeaderMismatch), an unsupported version is refused with
//     its supported list (400, -32022), an unknown method gets 404 with -32601, and no
//     Mcp-Session-Id is ever minted;
//   - anything else is legacy: initialize negotiates one of the legacy versions, and tools/list
//     and tools/call answer as they always have (these servers keep no session state, so
//     neither era needs one).
//
// See https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const (
	mcpModernVersion = "2026-07-28"
	// mcpLatestLegacyVersion is what initialize answers a client asking for a version this server
	// does not know.
	mcpLatestLegacyVersion = "2025-11-25"
	mcpMetaVersion         = "io.modelcontextprotocol/protocolVersion"
	mcpMetaServerInfo      = "io.modelcontextprotocol/serverInfo"
	errHeaderMismatch      = -32020
	errUnsupportedVersion  = -32022
	// mcpListTTLMs is the caching hint (ttlMs) a modern server/discover and tools/list result MUST
	// carry: this server's tools are fixed for its lifetime and the same for every caller
	// (cacheScope "public"), so a client may reuse the list for five minutes.
	mcpListTTLMs = 300000
)

// mcpLegacyVersions are the handshake revisions initialize accepts.
var mcpLegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// mcpTools is what a server offers: its tools and how to call them. call answers a tool-level
// failure as text with isError (the model sees it); rpcErr is for a malformed call.
type mcpTools interface {
	list() []map[string]any
	call(ctx context.Context, r *http.Request, name string, args map[string]any) (text string, isError bool, rpcErr *jsonRPCError)
}

// mcpServer serves tools on one Streamable HTTP endpoint, in both eras.
type mcpServer struct {
	name, version string
	tools         mcpTools
	// modernOnly refuses the handshake revisions, as a server of the current revision only does
	// (the conformance check ARC-10c binds a harness to one): a legacy request gets 400 naming
	// the versions served.
	modernOnly bool
}

func writeRPC(w http.ResponseWriter, status int, resp jsonRPCResponse) {
	resp.JSONRPC = "2.0"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s mcpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req jsonRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var params struct {
		Meta      map[string]any `json:"_meta"`
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
		Version   string         `json:"protocolVersion"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: -32602, Message: "invalid params"}})
			return
		}
	}
	version, modern := params.Meta[mcpMetaVersion].(string)
	if !modern && r.Header.Get("MCP-Protocol-Version") == mcpModernVersion {
		writeRPC(w, http.StatusBadRequest, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: errHeaderMismatch,
			Message: "Header mismatch: MCP-Protocol-Version is " + mcpModernVersion + " but the request carries no _meta protocol version"}})
		return
	}
	if modern {
		s.serveModern(w, r, req, version, params.Name, params.Arguments)
		return
	}
	if s.modernOnly {
		requested := params.Version
		if requested == "" {
			requested = r.Header.Get("MCP-Protocol-Version")
		}
		writeRPC(w, http.StatusBadRequest, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: errUnsupportedVersion,
			Message: "Unsupported protocol version: this server speaks only " + mcpModernVersion,
			Data:    map[string]any{"supported": []string{mcpModernVersion}, "requested": requested}}})
		return
	}
	s.serveLegacy(w, r, req, params.Version, params.Name, params.Arguments)
}

func (s mcpServer) serveModern(w http.ResponseWriter, r *http.Request, req jsonRPCRequest, version, name string, args map[string]any) {
	mismatch := func(msg string) {
		writeRPC(w, http.StatusBadRequest, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: errHeaderMismatch, Message: "Header mismatch: " + msg}})
	}
	if h := r.Header.Get("MCP-Protocol-Version"); h != version {
		mismatch(fmt.Sprintf("MCP-Protocol-Version header %q does not match the body's %q", h, version))
		return
	}
	if version != mcpModernVersion {
		writeRPC(w, http.StatusBadRequest, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: errUnsupportedVersion,
			Message: "Unsupported protocol version", Data: map[string]any{
				"supported": append([]string{mcpModernVersion}, mcpLegacyVersions...), "requested": version}}})
		return
	}
	if h := r.Header.Get("Mcp-Method"); h != req.Method {
		mismatch(fmt.Sprintf("Mcp-Method header %q does not match the body's %q", h, req.Method))
		return
	}
	if req.Method == "tools/call" {
		if h := decodeHeaderValue(r.Header.Get("Mcp-Name")); h != name {
			mismatch(fmt.Sprintf("Mcp-Name header %q does not match the body's %q", h, name))
			return
		}
	}
	complete := func(result map[string]any) {
		result["resultType"] = "complete"
		writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Result: result})
	}
	// cacheable adds the caching hints a modern discover or list result MUST carry
	// (https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching).
	cacheable := func(result map[string]any) map[string]any {
		result["ttlMs"], result["cacheScope"] = mcpListTTLMs, "public"
		return result
	}
	switch req.Method {
	case "server/discover":
		supported := []string{mcpModernVersion}
		if !s.modernOnly {
			supported = append(supported, mcpLegacyVersions...)
		}
		complete(cacheable(map[string]any{
			"supportedVersions": supported,
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"_meta":             map[string]any{mcpMetaServerInfo: map[string]any{"name": s.name, "version": s.version}},
		}))
	case "tools/list":
		complete(cacheable(map[string]any{"tools": s.tools.list()}))
	case "tools/call":
		text, isError, rpcErr := s.tools.call(r.Context(), r, name, args)
		if rpcErr != nil {
			writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Error: rpcErr})
			return
		}
		complete(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError})
	default:
		writeRPC(w, http.StatusNotFound, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: -32601, Message: "Method not found: " + req.Method}})
	}
}

func (s mcpServer) serveLegacy(w http.ResponseWriter, r *http.Request, req jsonRPCRequest, requested, name string, args map[string]any) {
	switch req.Method {
	case "initialize":
		version := mcpLatestLegacyVersion
		if slices.Contains(mcpLegacyVersions, requested) {
			version = requested
		}
		writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Result: map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": s.name, "version": s.version},
		}})
	case "notifications/initialized":
		// A notification carries no id and expects no body: 202 Accepted.
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Result: map[string]any{"tools": s.tools.list()}})
	case "tools/call":
		text, isError, rpcErr := s.tools.call(r.Context(), r, name, args)
		if rpcErr != nil {
			writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Error: rpcErr})
			return
		}
		writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError}})
	default:
		writeRPC(w, http.StatusOK, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: -32601, Message: "method not found: " + req.Method}})
	}
}

// decodeHeaderValue undoes the 2026-07-28 Base64 sentinel (=?base64?…?=) a client uses for a
// header value that is not plain ASCII.
func decodeHeaderValue(v string) string {
	inner, ok := strings.CutPrefix(v, "=?base64?")
	if !ok {
		return v
	}
	inner, ok = strings.CutSuffix(inner, "?=")
	if !ok {
		return v
	}
	b, err := base64.StdEncoding.DecodeString(inner)
	if err != nil {
		return v
	}
	return string(b)
}
