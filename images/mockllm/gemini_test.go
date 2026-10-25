package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
