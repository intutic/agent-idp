package arc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// MCPProtocolVersion is the MCP revision the client speaks: 2026-07-28, stateless (version,
// client identity and capabilities in every request's _meta, no session). Until 2026-10-23 it
// fell back to the initialize handshake for a server that did not speak it.
const MCPProtocolVersion = "2026-07-28"

// httpStatusError is a reply with a non-2xx status, its body kept for the error message.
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

// mcpClient is a minimal MCP 2026-07-28 client over Streamable HTTP. tools/list and tools/call
// are all a harness needs.
type mcpClient struct {
	binding Tool
	mu      sync.Mutex
	nextID  int
}

func (c *mcpClient) id() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	return c.nextID
}

// rpc sends one 2026-07-28 request.
func (c *mcpClient) rpc(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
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
	tools = gatedTools(tools)
	if complete {
		cache.tools, cache.done = tools, true
	}
	return tools
}

// GateURLEnv names Intutic's tool-call gate, set when the agent's GuardrailPolicy runs them
// (intutic.toolGates): every call to a bound tool is asked about first, and one it refuses or
// holds answers as the tool's own error does. Fail-closed: a gate that cannot answer refuses the call. The
// twin of arc_shim's intutic_gate.
const GateURLEnv = "AGENTIDP_INTUTIC_GATE_URL"

// gatedTools wraps each tool's call in IntuticGate.
func gatedTools(tools []BoundTool) []BoundTool {
	for i := range tools {
		name, call := tools[i].Name, tools[i].Call
		tools[i].Call = func(ctx context.Context, args map[string]any) (string, error) {
			// A refused call answers as a tool's own error does, so the model reads why.
			if refusal := IntuticGate(ctx, name, args); refusal != "" {
				return "error: " + refusal, nil
			}
			return call(ctx, args)
		}
	}
	return tools
}

type turnSessionKey struct{}

// withTurnSession is ctx for a turn of session: the gate is told the session a tool call is made in.
func withTurnSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, turnSessionKey{}, session)
}

// IntuticGate asks the gate whether a call to tool may run: "" when it may (or GateURLEnv is not
// set), else the gate's refusal.
func IntuticGate(ctx context.Context, tool string, args map[string]any) string {
	url := os.Getenv(GateURLEnv)
	if url == "" {
		return ""
	}
	session, _ := ctx.Value(turnSessionKey{}).(string)
	if args == nil {
		args = map[string]any{}
	}
	answer, _, err := httpJSON(ctx, http.MethodPost, url, "", map[string]any{"tool": tool, "input": args, "session": session}, nil)
	if err != nil {
		return fmt.Sprintf("[Intutic Governance] BLOCKED: the tool-call gate could not be reached (%v); %s was not run", err, tool)
	}
	if allowed, _ := answer["allowed"].(bool); allowed {
		return ""
	}
	if msg, _ := answer["message"].(string); msg != "" {
		return msg
	}
	return "[Intutic Governance] BLOCKED: " + tool + " was refused"
}
