// MCP over Streamable HTTP at the stateless 2026-07-28 revision. The handshake revisions before it
// (initialize; 2025-11-25 back to 2025-03-26) were served alongside until 2026-10-23, while kagent
// 0.10's go-sdk v1.6.1 still needed them.
//
// This file is kept byte-identical in cmd/memory-mcp, images/mock-mcp and images/puter-mcp, Go
// modules that share no code; hack/check-mcp-wire-sync.sh (make verify-generate) fails when they differ.
//
// A request's params._meta must carry io.modelcontextprotocol/protocolVersion. It is served
// statelessly; its MCP-Protocol-Version, Mcp-Method and (tools/call) Mcp-Name headers must match
// the body (400, -32020 HeaderMismatch); an unsupported version, or a request naming none (an
// initialize handshake), is refused with the supported list (400, -32022); an unknown method gets
// 404 with -32601; and no Mcp-Session-Id is ever minted.
//
// See https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const (
	mcpModernVersion      = "2026-07-28"
	mcpMetaVersion        = "io.modelcontextprotocol/protocolVersion"
	mcpMetaServerInfo     = "io.modelcontextprotocol/serverInfo"
	errHeaderMismatch     = -32020
	errUnsupportedVersion = -32022
	// mcpListTTLMs is the caching hint (ttlMs) a modern server/discover and tools/list result MUST
	// carry: this server's tools are fixed for its lifetime and the same for every caller
	// (cacheScope "public"), so a client may reuse the list for five minutes.
	mcpListTTLMs = 300000
)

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

// mcpServer serves tools on one Streamable HTTP endpoint.
type mcpServer struct {
	name, version string
	tools         mcpTools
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
	if !modern {
		requested := params.Version
		if requested == "" {
			requested = r.Header.Get("MCP-Protocol-Version")
		}
		writeRPC(w, http.StatusBadRequest, jsonRPCResponse{ID: req.ID, Error: &jsonRPCError{Code: errUnsupportedVersion,
			Message: "Unsupported protocol version: this server speaks only " + mcpModernVersion,
			Data:    map[string]any{"supported": []string{mcpModernVersion}, "requested": requested}}})
		return
	}
	s.serve(w, r, req, version, params.Name, params.Arguments)
}

func (s mcpServer) serve(w http.ResponseWriter, r *http.Request, req jsonRPCRequest, version, name string, args map[string]any) {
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
				"supported": []string{mcpModernVersion}, "requested": version}}})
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
		complete(cacheable(map[string]any{
			"supportedVersions": []string{mcpModernVersion},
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
