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

package intuticshim

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A Gemini CLI turn's request: a system instruction, a user prompt, the model's earlier function
// call (its thought signature beside it) and the function's response, and a declared tool in
// Gemini's schema dialect.
const geminiTurn = `{
  "systemInstruction": {"parts": [{"text": "be brief"}]},
  "contents": [
    {"role": "user", "parts": [{"text": "reverse abc"}]},
    {"role": "model", "parts": [{"text": "thinking...", "thought": true},
      {"functionCall": {"name": "reverse", "args": {"text": "abc"}}, "thoughtSignature": "sig-1"}]},
    {"role": "user", "parts": [{"functionResponse": {"name": "reverse", "response": {"output": "cba"}}}]}
  ],
  "tools": [{"functionDeclarations": [{"name": "reverse", "description": "reverses",
    "parameters": {"type": "OBJECT", "properties": {"text": {"type": "STRING"}}}}]}],
  "toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["reverse"]}},
  "generationConfig": {"temperature": 0.2, "maxOutputTokens": 512, "thinkingConfig": {"thinkingBudget": 4096}}
}`

func TestAGeminiRequestBecomesChatCompletions(t *testing.T) {
	raw, err := geminiToChat(geminiCall{model: "gemini-3-pro", stream: true}, []byte(geminiTurn))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []chatToolCall  `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice      json.RawMessage `json:"tool_choice"`
		MaxTokens       int             `json:"max_tokens"`
		ReasoningEffort string          `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "gemini-3-pro" || !got.Stream || got.MaxTokens != 512 || got.ReasoningEffort != "medium" {
		t.Errorf("model %q stream %v max_tokens %d effort %q", got.Model, got.Stream, got.MaxTokens, got.ReasoningEffort)
	}
	if len(got.Messages) != 4 || got.Messages[0].Role != "system" || got.Messages[1].Role != "user" ||
		got.Messages[2].Role != "assistant" || got.Messages[3].Role != "tool" {
		t.Fatalf("messages = %s", raw)
	}
	call := got.Messages[2].ToolCalls
	if len(call) != 1 || call[0].Function.Name != "reverse" || call[0].Function.Arguments != `{"text": "abc"}` ||
		call[0].ProviderSpecificFields["thought_signature"] != "sig-1" {
		t.Errorf("the model's call = %+v, want reverse with its args and thought signature", call)
	}
	if got.Messages[3].ToolCallID != call[0].ID || string(got.Messages[3].Content) != `"cba"` {
		t.Errorf("the response %s answers %q, want the call %q with its output", got.Messages[3].Content, got.Messages[3].ToolCallID, call[0].ID)
	}
	if string(got.Messages[2].Content) != "" && string(got.Messages[2].Content) != "null" {
		t.Errorf("a thought is no answer the model gave: %s", got.Messages[2].Content)
	}
	if len(got.Tools) != 1 || !strings.Contains(string(got.Tools[0].Function.Parameters), `"type":"object"`) ||
		!strings.Contains(string(got.Tools[0].Function.Parameters), `"type":"string"`) {
		t.Errorf("tools = %+v, want JSON Schema types", got.Tools)
	}
	if !strings.Contains(string(got.ToolChoice), `"name":"reverse"`) {
		t.Errorf("tool_choice = %s, want the one allowed function", got.ToolChoice)
	}
}

func TestAChatAnswerBecomesGemini(t *testing.T) {
	answer := `{"model":"gemini-3-pro","choices":[{"finish_reason":"tool_calls","message":{"content":"on it",
		"tool_calls":[{"id":"call_1__thought__sig-2","type":"function","function":{"name":"reverse","arguments":"{\"text\":\"abc\"}"}}]}}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	var got struct {
		Candidates []struct {
			Content struct {
				Role  string           `json:"role"`
				Parts []map[string]any `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata map[string]int `json:"usageMetadata"`
	}
	if err := json.Unmarshal(chatToGemini(200, []byte(answer)), &got); err != nil {
		t.Fatal(err)
	}
	parts := got.Candidates[0].Content.Parts
	if len(parts) != 2 || parts[0]["text"] != "on it" || got.Candidates[0].FinishReason != "STOP" || got.UsageMetadata["totalTokenCount"] != 15 {
		t.Fatalf("answer = %+v", got)
	}
	call, _ := parts[1]["functionCall"].(map[string]any)
	if call["name"] != "reverse" || call["id"] != "call_1" || parts[1]["thoughtSignature"] != "sig-2" {
		t.Errorf("the call part = %+v, want reverse, its id and the signature the id carried", parts[1])
	}
	if args, _ := call["args"].(map[string]any); args["text"] != "abc" {
		t.Errorf("args = %v", call["args"])
	}
	// An error answer keeps its status, in Gemini's shape.
	var e struct {
		Error struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(chatToGemini(403, []byte(`{"error":{"message":"Forbidden tool call","type":"policy_denied"}}`)), &e)
	if e.Error.Code != 403 || e.Error.Status != "PERMISSION_DENIED" || e.Error.Message != "Forbidden tool call" {
		t.Errorf("error = %+v", e)
	}
}

// A streamed answer: text as it comes, the tool call (its arguments in pieces) whole at the end
// with the finish reason and the usage, and the proxy's SSE comments dropped.
func TestAChatStreamBecomesGemini(t *testing.T) {
	stream := ": intutic-refusal {}\n\n" +
		`data: {"model":"m","choices":[{"delta":{"content":"on "}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"it"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"reverse","arguments":"{\"te"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"xt\":\"abc\"}"},` +
		`"provider_specific_fields":{"thought_signature":"s"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` + "\n\n" +
		"data: [DONE]\n\n"
	out, err := io.ReadAll(newGeminiStream(io.NopCloser(strings.NewReader(stream)), geminiCall{stream: true, sse: true}))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Contains(text, "intutic-refusal") {
		t.Errorf("an SSE comment reached a Gemini client, which parses every line as JSON: %q", text)
	}
	var chunks []map[string]any
	for l := range strings.SplitSeq(text, "\n") {
		if d, ok := strings.CutPrefix(l, "data: "); ok {
			var c map[string]any
			if err := json.Unmarshal([]byte(d), &c); err != nil {
				t.Fatalf("chunk %q: %v", d, err)
			}
			chunks = append(chunks, c)
		}
	}
	if len(chunks) != 3 {
		t.Fatalf("%d chunks, want two of text and the last: %s", len(chunks), text)
	}
	last := chunks[2]["candidates"].([]any)[0].(map[string]any)
	part := last["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	call := part["functionCall"].(map[string]any)
	if call["name"] != "reverse" || call["args"].(map[string]any)["text"] != "abc" || part["thoughtSignature"] != "s" || last["finishReason"] != "STOP" {
		t.Errorf("last chunk = %v", last)
	}
	if u, _ := chunks[2]["usageMetadata"].(map[string]any); u["totalTokenCount"] != float64(7) {
		t.Errorf("usage = %v", chunks[2]["usageMetadata"])
	}
	// Without ?alt=sse, the same chunks are one JSON array.
	out, _ = io.ReadAll(newGeminiStream(io.NopCloser(strings.NewReader(stream)), geminiCall{stream: true}))
	var array []any
	if err := json.Unmarshal(out, &array); err != nil || len(array) != 3 {
		t.Errorf("array form: %v %q", err, out)
	}
}

func TestGeminiCallsAreRecognised(t *testing.T) {
	for _, tc := range []struct {
		method, url     string
		gemini, ok, sse bool
	}{
		{http.MethodPost, "/v1beta/models/gemini-3-pro:streamGenerateContent?alt=sse", true, true, true},
		{http.MethodPost, "/v1beta/models/gemini-3-pro:generateContent", true, true, false},
		{http.MethodPost, "/v1beta/models/gemini-3-pro:countTokens", true, false, false},
		{http.MethodGet, "/v1beta/models", true, false, false},
		{http.MethodPost, "/v1/chat/completions", false, false, false},
	} {
		call, gemini, ok := geminiGeneration(httptest.NewRequest(tc.method, tc.url, nil))
		if gemini != tc.gemini || ok != tc.ok || call.sse != tc.sse || (ok && call.model != "gemini-3-pro") {
			t.Errorf("%s %s: %+v gemini %v ok %v", tc.method, tc.url, call, gemini, ok)
		}
	}
}

// Behind the Intutic proxy, the guardian sends a Gemini harness's model call to it as Chat
// Completions and answers in Gemini's API, streamed or not; countTokens goes past it, to the relay.
func TestTheGuardianServesGeminiThroughTheIntuticProxy(t *testing.T) {
	var gotPath, gotModel string
	fakeIntutic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotPath, gotModel = r.URL.Path, body.Model
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(fakeIntutic.Close)
	var relayed string
	router := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		relayed = r.URL.Path
		_, _ = io.WriteString(w, `{"totalTokens":3}`)
	})
	p := NewProxy(fakeIntutic.URL, testUpstreamKey, Config{Intutic: true})
	relay := httptest.NewServer(p.IntuticRelay(router.URL))
	t.Cleanup(relay.Close)
	saved := IntuticRelayURL
	IntuticRelayURL = relay.URL
	t.Cleanup(func() { IntuticRelayURL = saved })

	send := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`))
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	rec := send("/v1beta/models/gemini-3-pro:generateContent?key=placeholder")
	if gotPath != geminiChatPath || intuticModelName(gotModel) != "gemini-3-pro" || !strings.HasPrefix(gotModel, intuticAliasPrefix) {
		t.Errorf("the proxy got %s for model %q, want Chat Completions for gemini-3-pro, named for it", gotPath, gotModel)
	}
	if !strings.Contains(rec.Body.String(), `"candidates"`) || !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Errorf("answer = %d %s, want Gemini's", rec.Code, rec.Body)
	}
	rec = send("/v1beta/models/gemini-3-pro:streamGenerateContent?alt=sse")
	if rec.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(rec.Body.String(), `data: {"candidates"`) ||
		!strings.Contains(rec.Body.String(), `"finishReason":"STOP"`) {
		t.Errorf("stream = %q %q, want Gemini's events", rec.Header().Get("Content-Type"), rec.Body)
	}
	gotPath = ""
	rec = send("/v1beta/models/gemini-3-pro:countTokens")
	if relayed != "/v1beta/models/gemini-3-pro:countTokens" || gotPath != "" || !strings.Contains(rec.Body.String(), "totalTokens") {
		t.Errorf("countTokens went to %q (the proxy saw %q): %s; want the router, past the proxy", relayed, gotPath, rec.Body)
	}
}

// Antigravity sends a call's functionResponse in the model-role content that made the call: it
// becomes the call's tool message all the same.
func TestAModelRoleFunctionResponseIsTheCallsResult(t *testing.T) {
	turn := `{"contents": [
	  {"role": "user", "parts": [{"text": "run it"}]},
	  {"role": "model", "parts": [{"functionCall": {"name": "run_command", "args": {"CommandLine": "ls"}}},
	    {"functionResponse": {"name": "run_command", "response": {"output": "blocked by hook"}}}]}
	]}`
	raw, err := geminiToChat(geminiCall{model: "m"}, []byte(turn))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []chatToolCall  `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 || got.Messages[1].Role != "assistant" || got.Messages[2].Role != "tool" {
		t.Fatalf("messages = %s", raw)
	}
	if got.Messages[2].ToolCallID != got.Messages[1].ToolCalls[0].ID || string(got.Messages[2].Content) != `"blocked by hook"` {
		t.Errorf("the response %s answers %q, want the call %q", got.Messages[2].Content, got.Messages[2].ToolCallID, got.Messages[1].ToolCalls[0].ID)
	}
}
