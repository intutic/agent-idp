package arc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestToolsFromEnv(t *testing.T) {
	tools := toolsFromEnv([]string{
		"TOOL_WEB_SEARCH_URL=http://s/mcp", "TOOL_WEB_SEARCH_TOKEN=t", "TOOL_WEB_SEARCH_TOOLS=echo, find ,",
		"TOOL_MANUAL_URL=http://m/utcp", "TOOL_MANUAL_PROTOCOL=UTCP", "PATH=/bin", "TOOL_X_OTHER=ignored",
	})
	if len(tools) != 2 {
		t.Fatalf("tools = %+v", tools)
	}
	if m := tools[0]; m.Name != "manual" || m.Protocol != "utcp" || m.URL != "http://m/utcp" {
		t.Errorf("manual = %+v", m)
	}
	if w := tools[1]; w.Name != "web_search" || w.Protocol != "mcp" || w.Token != "t" || len(w.Allowed) != 2 || w.Allowed[1] != "find" {
		t.Errorf("web_search = %+v", w)
	}
}

func TestUTCPToolPresentsTheTokenAsTheManualSays(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": []any{map[string]any{
				"name": "echo", "description": "Echoes", "inputs": map[string]any{"type": "object"},
				"tool_call_template": map[string]any{"call_template_type": "http", "url": srv.URL + "/echo", "http_method": "POST",
					"auth": map[string]any{"auth_type": "api_key", "api_key": "Bearer ${TOKEN}", "var_name": "Authorization", "location": "header"}},
			}}})
			return
		}
		var args map[string]string
		_ = json.NewDecoder(r.Body).Decode(&args)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "utcp-echo: " + args["text"]})
	}))
	defer srv.Close()

	rt := &Runtime{Tools: []Tool{{Name: "manual", URL: srv.URL + "/utcp", Token: "tok", Protocol: "utcp"}}}
	tools := rt.BoundTools(context.Background())
	if len(tools) != 1 || tools[0].Name != "echo" || tools[0].Binding != "manual" {
		t.Fatalf("tools = %+v", tools)
	}
	got, err := tools[0].Call(context.Background(), map[string]any{"text": "hi"})
	if err != nil || got != "utcp-echo: hi" {
		t.Errorf("call = %q, %v", got, err)
	}
}

func TestSameToolFromTwoBindingsIsPrefixed(t *testing.T) {
	a, b := fakeMCP("a"), fakeMCP("b")
	defer a.Close()
	defer b.Close()
	rt := &Runtime{Tools: []Tool{
		{Name: "one", URL: a.URL, Token: "a", Protocol: "mcp", Allowed: []string{"echo"}},
		{Name: "two", URL: b.URL, Token: "b", Protocol: "mcp", Allowed: []string{"echo"}},
	}}
	tools := rt.BoundTools(context.Background())
	if len(tools) != 2 || tools[0].Name != "one_echo" || tools[1].Name != "two_echo" {
		t.Errorf("tools = %+v", tools)
	}
}

// With Intutic's gate set, a call it refuses does not run, one it allows does, a gate that cannot
// answer refuses, and the gate is told the turn's session.
func TestIntuticGateIsAskedBeforeEachToolCall(t *testing.T) {
	var asked []map[string]any
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		_ = json.NewDecoder(r.Body).Decode(&q)
		asked = append(asked, q)
		_ = json.NewEncoder(w).Encode(map[string]any{"allowed": q["tool"] != "reverse", "message": "[Intutic Governance] HELD: reverse"})
	}))
	defer gate.Close()
	ran := 0
	tool := func(name string) BoundTool {
		return BoundTool{Name: name, Call: func(context.Context, map[string]any) (string, error) { ran++; return "ok", nil }}
	}
	t.Setenv(GateURLEnv, gate.URL+"/check")
	ctx := withTurnSession(context.Background(), "s9")
	gated := gatedTools([]BoundTool{tool("reverse"), tool("echo")})
	if out, err := gated[0].Call(ctx, map[string]any{"text": "abc"}); err != nil || out != "error: [Intutic Governance] HELD: reverse" || ran != 0 {
		t.Fatalf("reverse: %q %v, ran %d; want the refusal as the tool's error, and it not run", out, err, ran)
	}
	if out, err := gated[1].Call(ctx, nil); err != nil || out != "ok" || ran != 1 {
		t.Errorf("echo: %q %v, ran %d", out, err, ran)
	}
	if asked[0]["session"] != "s9" || asked[0]["tool"] != "reverse" {
		t.Errorf("asked %v, want the turn's session and the tool", asked[0])
	}
	t.Setenv(GateURLEnv, "http://127.0.0.1:9/check")
	if out, _ := gated[1].Call(ctx, nil); !strings.HasPrefix(out, "error: ") || !strings.Contains(out, "could not be reached") || ran != 1 {
		t.Errorf("an unreachable gate: %q, ran %d; want it refused", out, ran)
	}
}
