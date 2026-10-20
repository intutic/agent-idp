package arc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// MCPProtocolVersion is the MCP revision the client speaks first: 2026-07-28, stateless (version,
// client identity and capabilities in every request's _meta, no session). A tool server that
// does not speak it is spoken to in MCPLegacyProtocolVersion, the initialize handshake.
const (
	MCPProtocolVersion       = "2026-07-28"
	MCPLegacyProtocolVersion = "2025-11-25"
)

// httpStatusError is a reply with a non-2xx status, kept whole so the MCP client can tell a
// modern server's protocol error from a legacy server's refusal of a modern request.
type httpStatusError struct {
	url    string
	status int
	body   []byte
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s returned %d: %.200s", e.url, e.status, e.body)
}

// BoundTool is one tool the model may call: its name, description, JSON-schema parameters,
// and Call, which runs it with the model's arguments and returns its result as text.
type BoundTool struct {
	Name        string
	Description string
	Parameters  map[string]any
	Binding     string
	Call        func(ctx context.Context, args map[string]any) (string, error)
}

var toolHTTP = &http.Client{Timeout: 60 * time.Second}

// httpJSON sends body (nil for none) and decodes a JSON reply, or the last event of a
// server-sent-events reply (MCP Streamable HTTP answers either way). It returns the decoded
// object and the response headers.
func httpJSON(ctx context.Context, method, url, token string, body any, extra http.Header) (map[string]any, http.Header, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extra {
		req.Header[k] = v
	}
	resp, err := toolHTTP.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s unreachable: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, nil, &httpStatusError{url: url, status: resp.StatusCode, body: raw}
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, resp.Header, nil
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				var ev map[string]any
				if json.Unmarshal([]byte(strings.TrimSpace(data)), &ev) == nil {
					out = ev
				}
			}
		}
		return out, resp.Header, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("%s: decoding reply: %w", url, err)
	}
	return out, resp.Header, nil
}

// mcpClient is a minimal MCP client over Streamable HTTP, dual-era: it speaks 2026-07-28 first
// and falls back to the initialize handshake for a server that refuses a modern request without a
// modern protocol error, remembering the server's era (per the spec's HTTP backward-compatibility
// rule). tools/list and tools/call are all a harness needs.
type mcpClient struct {
	binding Tool
	mu      sync.Mutex
	legacy  bool   // the server speaks only the handshake revisions
	session string // legacy only: the server's Mcp-Session-Id, if it assigned one
	nextID  int
}

// mcpModernErrors are the JSON-RPC codes only a 2026-07-28 server answers a modern request with:
// header mismatch, unsupported version, method not found (with a 404).
var mcpModernErrors = map[float64]bool{-32020: true, -32022: true, -32601: true}

func (c *mcpClient) id() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	return c.nextID
}

// rpc sends one request in the server's era, establishing the era (and, legacy, the session) on
// first use.
func (c *mcpClient) rpc(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	c.mu.Lock()
	legacy := c.legacy
	c.mu.Unlock()
	if !legacy {
		result, err := c.modern(ctx, method, params)
		var status *httpStatusError
		if err == nil || !errors.As(err, &status) || status.status < 400 || status.status >= 500 || isModernError(status.body) {
			return result, err
		}
		if err := c.initialize(ctx); err != nil {
			return nil, err
		}
	}
	return c.legacyRPC(ctx, method, params, false)
}

func isModernError(body []byte) bool {
	var reply struct {
		Error *struct {
			Code float64 `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &reply) == nil && reply.Error != nil && mcpModernErrors[reply.Error.Code]
}

func (c *mcpClient) modern(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	p["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    MCPProtocolVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "arc-go", "version": "0.2.0"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	headers := http.Header{"Mcp-Protocol-Version": {MCPProtocolVersion}, "Mcp-Method": {method}}
	if name, ok := params["name"].(string); ok && method == "tools/call" {
		headers.Set("Mcp-Name", mcpHeaderValue(name))
	}
	reply, _, err := httpJSON(ctx, http.MethodPost, c.binding.URL, c.binding.Token,
		map[string]any{"jsonrpc": "2.0", "id": c.id(), "method": method, "params": p}, headers)
	if err != nil {
		return nil, err
	}
	return rpcResult(c.binding.Name, method, reply)
}

// mcpHeaderValue is a value for an Mcp-* header: as is when it is plain visible ASCII, else in
// the 2026-07-28 Base64 sentinel form.
func mcpHeaderValue(v string) string {
	plain := v != "" && strings.TrimSpace(v) == v && !strings.HasPrefix(v, "=?base64?")
	for _, r := range v {
		if r < 0x20 || r > 0x7e {
			plain = false
		}
	}
	if plain {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// initialize runs the legacy handshake and records the server's era as legacy.
func (c *mcpClient) initialize(ctx context.Context) error {
	if _, err := c.legacyRPC(ctx, "initialize", map[string]any{
		"protocolVersion": MCPLegacyProtocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "arc-go", "version": "0.2.0"},
	}, false); err != nil {
		return err
	}
	if _, err := c.legacyRPC(ctx, "notifications/initialized", nil, true); err != nil {
		return err
	}
	c.mu.Lock()
	c.legacy = true
	c.mu.Unlock()
	return nil
}

func (c *mcpClient) legacyRPC(ctx context.Context, method string, params map[string]any, notify bool) (map[string]any, error) {
	payload := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		payload["params"] = params
	}
	if !notify {
		payload["id"] = c.id()
	}
	extra := http.Header{"Mcp-Protocol-Version": {MCPLegacyProtocolVersion}}
	c.mu.Lock()
	if c.session != "" {
		extra.Set("Mcp-Session-Id", c.session)
	}
	c.mu.Unlock()
	reply, headers, err := httpJSON(ctx, http.MethodPost, c.binding.URL, c.binding.Token, payload, extra)
	if err != nil {
		return nil, err
	}
	if s := headers.Get("Mcp-Session-Id"); s != "" {
		c.mu.Lock()
		c.session = s
		c.mu.Unlock()
	}
	if notify {
		return nil, nil
	}
	return rpcResult(c.binding.Name, method, reply)
}

func rpcResult(binding, method string, reply map[string]any) (map[string]any, error) {
	if e, ok := reply["error"].(map[string]any); ok {
		return nil, fmt.Errorf("%s: %s: %v", binding, method, e["message"])
	}
	result, _ := reply["result"].(map[string]any)
	return result, nil
}

func (c *mcpClient) tools(ctx context.Context) ([]BoundTool, error) {
	listed, err := c.rpc(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	specs, _ := listed["tools"].([]any)
	out := make([]BoundTool, 0, len(specs))
	for _, s := range specs {
		spec, _ := s.(map[string]any)
		name, _ := spec["name"].(string)
		desc, _ := spec["description"].(string)
		out = append(out, BoundTool{
			Name: name, Description: desc, Parameters: schemaOf(spec["inputSchema"]), Binding: c.binding.Name,
			Call: func(ctx context.Context, args map[string]any) (string, error) { return c.call(ctx, name, args) },
		})
	}
	return out, nil
}

func (c *mcpClient) call(ctx context.Context, name string, args map[string]any) (string, error) {
	result, err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var text strings.Builder
	content, _ := result["content"].([]any)
	for _, c := range content {
		if part, _ := c.(map[string]any); part["type"] == "text" {
			s, _ := part["text"].(string)
			text.WriteString(s)
		}
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return "error: " + text.String(), nil
	}
	return text.String(), nil
}

// utcpTools reads a UTCP manual and returns its http tools.
func utcpTools(ctx context.Context, binding Tool) ([]BoundTool, error) {
	manual, _, err := httpJSON(ctx, http.MethodGet, binding.URL, binding.Token, nil, nil)
	if err != nil {
		return nil, err
	}
	specs, _ := manual["tools"].([]any)
	out := make([]BoundTool, 0, len(specs))
	for _, s := range specs {
		spec, _ := s.(map[string]any)
		name, _ := spec["name"].(string)
		desc, _ := spec["description"].(string)
		template, _ := spec["tool_call_template"].(map[string]any)
		out = append(out, BoundTool{
			Name: name, Description: desc, Parameters: schemaOf(spec["inputs"]), Binding: binding.Name,
			Call: func(ctx context.Context, args map[string]any) (string, error) {
				return utcpCall(ctx, template, binding.Token, args)
			},
		})
	}
	return out, nil
}

// utcpCall runs one http call template, presenting the token where its auth says to.
func utcpCall(ctx context.Context, template map[string]any, token string, args map[string]any) (string, error) {
	if kind, _ := template["call_template_type"].(string); kind != "http" {
		return "", fmt.Errorf("UTCP call template %q is not supported (http only)", kind)
	}
	extra := http.Header{}
	if auth, _ := template["auth"].(map[string]any); auth["auth_type"] == "api_key" {
		location, _ := auth["location"].(string)
		if location == "" || location == "header" {
			name, _ := auth["var_name"].(string)
			if name == "" {
				name = "Authorization"
			}
			value, _ := auth["api_key"].(string)
			extra.Set(name, strings.ReplaceAll(value, "${TOKEN}", token))
		}
	}
	method, _ := template["http_method"].(string)
	method = strings.ToUpper(method)
	if method == "" {
		method = http.MethodPost
	}
	url, _ := template["url"].(string)
	var body any = args
	if method == http.MethodGet {
		body = nil
	}
	reply, _, err := httpJSON(ctx, method, url, "", body, extra)
	if err != nil {
		return "", err
	}
	if text, ok := reply["text"].(string); ok {
		return text, nil
	}
	raw, _ := json.Marshal(reply)
	return string(raw), nil
}

func schemaOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && len(m) > 0 {
		return m
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// toolCache holds what BoundTools discovered, once every binding answered.
type toolCache struct {
	mu    sync.Mutex
	tools []BoundTool
	done  bool
}

// BoundTools returns every tool the agent's bindings offer, narrowed to each binding's
// allowlist and named for the model (a tool's own name, prefixed with its binding only where
// two bindings offer the same one). Discovered once; a binding that could not be reached is
// retried on the next call.
func (rt *Runtime) BoundTools(ctx context.Context) []BoundTool {
	cache := &rt.toolCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.done {
		return cache.tools
	}
	var tools []BoundTool
	complete := true
	for _, binding := range rt.Tools {
		if binding.URL == "" {
			continue
		}
		var found []BoundTool
		var err error
		if binding.Protocol == "utcp" {
			found, err = utcpTools(ctx, binding)
		} else {
			found, err = (&mcpClient{binding: binding}).tools(ctx)
		}
		if err != nil {
			log.Printf("arc: tool binding %s: %v", binding.Name, err)
			complete = false
			continue
		}
		for _, t := range found {
			if len(binding.Allowed) == 0 || slices.Contains(binding.Allowed, t.Name) {
				tools = append(tools, t)
			}
		}
	}
	counts := map[string]int{}
	for _, t := range tools {
		counts[t.Name]++
	}
	for i := range tools {
		if counts[tools[i].Name] > 1 {
			tools[i].Name = tools[i].Binding + "_" + tools[i].Name
		}
	}
	if complete {
		cache.tools, cache.done = tools, true
	}
	return tools
}
