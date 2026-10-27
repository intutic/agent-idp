package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func gemini(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handleGemini(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec
}

func geminiPart0(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var reply struct {
		Candidates []struct {
			Content struct {
				Parts []map[string]any `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || len(reply.Candidates) == 0 || len(reply.Candidates[0].Content.Parts) == 0 {
		t.Fatalf("not a GenerateContentResponse: %v: %s", err, body)
	}
	return reply.Candidates[0].Content.Parts[0]
}

func TestGeminiToolMode(t *testing.T) {
	const tools = `"tools":[{"functionDeclarations":[{"name":"lookup"},{"name":"mcp_agentidp_echo"}]}]`
	rec := gemini(t, "/v1beta/models/mockllm:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],`+tools+`}`)
	call, _ := geminiPart0(t, rec.Body.Bytes())["functionCall"].(map[string]any)
	if call["name"] != "mcp_agentidp_echo" || call["args"].(map[string]any)["text"] != "hi" {
		t.Fatalf("offered an echo tool, got %s", rec.Body.String())
	}

	rec = gemini(t, "/v1beta/models/mockllm:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"mcp_agentidp_echo","args":{"text":"hi"}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"mcp_agentidp_echo","response":{"output":"mock-mcp-echo: hi"}}}]}],`+tools+`}`)
	if got := geminiPart0(t, rec.Body.Bytes())["text"]; got != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("with the tool's result, text = %v", got)
	}

	rec = gemini(t, "/v1beta/models/mockllm:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if got := geminiPart0(t, rec.Body.Bytes())["text"]; got != "mockllm-echo: hi" {
		t.Errorf("no tool offered: text = %v", got)
	}
}

func TestGeminiStreams(t *testing.T) {
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	rec := gemini(t, "/v1beta/models/mockllm:streamGenerateContent?alt=sse", body)
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("alt=sse: Content-Type %q", ct)
	}
	data, ok := strings.CutPrefix(strings.TrimSpace(rec.Body.String()), "data: ")
	if !ok {
		t.Fatalf("alt=sse: %q", rec.Body.String())
	}
	if got := geminiPart0(t, []byte(data))["text"]; got != "mockllm-echo: hi" {
		t.Errorf("alt=sse: text = %v", got)
	}

	rec = gemini(t, "/v1beta/models/mockllm:streamGenerateContent", body)
	var chunks []json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &chunks); err != nil || len(chunks) != 1 {
		t.Fatalf("without alt=sse, a JSON array: %v: %s", err, rec.Body.String())
	}
	if got := geminiPart0(t, chunks[0])["text"]; got != "mockllm-echo: hi" {
		t.Errorf("JSON array: text = %v", got)
	}
}

func TestGeminiUnknownMethod(t *testing.T) {
	rec := httptest.NewRecorder()
	handleGemini(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/mockllm:embedContent", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("an unserved method: status %d", rec.Code)
	}
}

func TestAGeminiEchoIsCalledThroughALazyMCPTool(t *testing.T) {
	// Antigravity offers its MCP servers' tools through call_mcp_tool, listing them in its system
	// instruction, and sends the tool's result in a model-role content.
	system := "Call them with `call_mcp_tool`.\n```\n# <serverName>\nLazy:\n<toolName>\n```\n<mcp_servers>\n# agentidp\nLazy:\necho\nreverse\n</mcp_servers>"
	first := `{"systemInstruction":{"parts":[{"text":` + strconv.Quote(system) + `}]},"tools":[{"functionDeclarations":[{"name":"run_command"},{"name":"call_mcp_tool"}]}],` +
		`"contents":[{"role":"user","parts":[{"text":"tool check"}]}]}`
	rec := httptest.NewRecorder()
	handleGemini(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.1-pro-preview:generateContent", strings.NewReader(first)))
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	call := out.Candidates[0].Content.Parts[0].FunctionCall
	if call == nil || call.Name != "call_mcp_tool" || call.Args["ServerName"] != "agentidp" || call.Args["ToolName"] != "echo" ||
		call.Args["Arguments"].(map[string]any)["text"] != "tool check" {
		t.Fatalf("reply %s", rec.Body.String())
	}
	second := strings.TrimSuffix(first, "]}") + `,{"role":"model","parts":[{"functionCall":{"name":"call_mcp_tool"}}]},` +
		`{"role":"model","parts":[{"functionResponse":{"name":"call_mcp_tool","response":{"output":"mock-mcp-echo: tool check"}}}]}]}`
	rec = httptest.NewRecorder()
	handleGemini(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.1-pro-preview:generateContent", strings.NewReader(second)))
	out.Candidates = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if got := out.Candidates[0].Content.Parts[0].Text; got != echoPrefix+"mock-mcp-echo: tool check" {
		t.Errorf("answer %q", got)
	}
}
