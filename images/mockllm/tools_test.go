package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, h http.HandlerFunc, body, session string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if session != "" {
		req.Header.Set("X-AgentIDP-Session", session)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	return out
}

func TestChatCompletionsToolMode(t *testing.T) {
	call := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"lookup"}},{"type":"function","function":{"name":"mcp_echo"}}]}`, "s-chat")
	choice := call["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("offered an echo tool, got %v", choice)
	}
	fn := choice["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "mcp_echo" || fn["arguments"] != `{"text":"hi"}` {
		t.Errorf("tool call = %v", fn)
	}

	answer := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_mockllm_echo","type":"function","function":{"name":"mcp_echo","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_mockllm_echo","content":"mock-mcp-echo: hi"}],
		"tools":[{"type":"function","function":{"name":"mcp_echo"}}]}`, "s-chat")
	msg := answer["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("with the tool result, content = %v", msg["content"])
	}

	plain := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup"}}]}`, "")
	if got := plain["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "mockllm-echo: hi" {
		t.Errorf("no echo tool offered: content = %v, want the plain echo", got)
	}
}

// A prompt carrying reverseMarker is answered with a call to the offered reverse tool, on every
// API, and on a tool catalog by searching for it: the call ARC-22 and M52 have a policy refuse.
func TestReverseMarkerCallsTheReverseTool(t *testing.T) {
	const prompt = "probe mockllm-call-reverse"
	chat := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"`+prompt+`"}],
		"tools":[{"type":"function","function":{"name":"mcp_echo"}},{"type":"function","function":{"name":"mcp_reverse"}}]}`, "")
	fn := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "mcp_reverse" {
		t.Errorf("chat completions called %v, want mcp_reverse", fn["name"])
	}
	msg := post(t, handleAnthropicMessages, `{"messages":[{"role":"user","content":"`+prompt+`"}],"tools":[{"name":"mcp__t__echo"},{"name":"mcp__t__reverse"}]}`, "")
	if got := msg["content"].([]any)[0].(map[string]any)["name"]; got != "mcp__t__reverse" {
		t.Errorf("messages called %v, want mcp__t__reverse", got)
	}
	resp := post(t, handleResponses, `{"input":"`+prompt+`","tools":[{"type":"function","name":"echo"},{"type":"function","name":"reverse"}]}`, "")
	if got := resp["output"].([]any)[0].(map[string]any)["name"]; got != "reverse" {
		t.Errorf("responses called %v, want reverse", got)
	}
	search := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"`+prompt+`"}],
		"tools":[{"type":"function","function":{"name":"search_tool"}},{"type":"function","function":{"name":"use_tool"}}]}`, "")
	fn = search["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != `{"query":"reverse"}` {
		t.Errorf("a catalog is searched with %v, want the reverse tool", fn["arguments"])
	}
}

func TestAnthropicMessagesToolMode(t *testing.T) {
	call := post(t, handleAnthropicMessages, `{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"mcp__tools__echo"}]}`, "s-anthropic")
	block := call["content"].([]any)[0].(map[string]any)
	if call["stop_reason"] != "tool_use" || block["name"] != "mcp__tools__echo" || block["input"].(map[string]any)["text"] != "hi" {
		t.Fatalf("tool_use = %v", call)
	}
	answer := post(t, handleAnthropicMessages, `{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"tool_use","id":"call_mockllm_echo","name":"mcp__tools__echo","input":{"text":"hi"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_mockllm_echo","content":[{"type":"text","text":"mock-mcp-echo: hi"}]}]}],
		"tools":[{"name":"mcp__tools__echo"}]}`, "s-anthropic")
	if got := answer["content"].([]any)[0].(map[string]any)["text"]; got != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("with the tool result, text = %v", got)
	}
}

func TestResponsesToolMode(t *testing.T) {
	call := post(t, handleResponses, `{"input":[{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"echo"}]}`, "s-responses")
	item := call["output"].([]any)[0].(map[string]any)
	if item["type"] != "function_call" || item["name"] != "echo" || item["arguments"] != `{"text":"hi"}` {
		t.Fatalf("function_call = %v", item)
	}
	answer := post(t, handleResponses, `{"input":[{"role":"user","content":"hi"},
		{"type":"function_call","call_id":"call_mockllm_echo","name":"echo","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_mockllm_echo","output":"mock-mcp-echo: hi"}],
		"tools":[{"type":"function","name":"echo"}]}`, "s-responses")
	part := answer["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if part["text"] != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("with the tool result, text = %v", part["text"])
	}
	// LiteLLM v1.104's bridge of an Anthropic turn holding a tool_result and text: the output, then
	// a user message. Still the tool's answer, not a new prompt to call the tool for.
	trailing := post(t, handleResponses, `{"input":[{"role":"user","content":"hi"},
		{"type":"function_call","call_id":"call_mockllm_echo","name":"echo","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_mockllm_echo","output":"mock-mcp-echo: hi"},
		{"role":"user","content":"<system-reminder>keep going</system-reminder>"}],
		"tools":[{"type":"function","name":"echo"}]}`, "s-responses")
	item = trailing["output"].([]any)[0].(map[string]any)
	if item["type"] != "message" {
		t.Fatalf("with text after the tool result, output = %v; want the answer, not another call", item)
	}
}

func TestDebugRequestsBySession(t *testing.T) {
	post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"echo"}}]}`, "s-log")
	rec := httptest.NewRecorder()
	handleDebugRequests(rec, httptest.NewRequest(http.MethodGet, "/debug/requests?session=s-log", nil))
	var got []loggedRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Session != "s-log" || len(got[0].Tools) != 1 || got[0].Tools[0] != "echo" || got[0].HadToolResult {
		t.Errorf("log for s-log = %+v", got)
	}
}

func TestToolResultText(t *testing.T) {
	for in, want := range map[string]string{
		`mock-mcp-echo: hi`:               "mock-mcp-echo: hi",
		`{"result": "mock-mcp-echo: hi"}`: "mock-mcp-echo: hi",
		`{"text": "mock-utcp-echo: hi"}`:  "mock-utcp-echo: hi",
		`{"a": "1", "b": "2"}`:            `{"a": "1", "b": "2"}`,
		`{"result": {"nested": true}}`:    `{"result": {"nested": true}}`,
		`{"output": "<untrusted_context>\nmock-mcp-echo: hi\n</untrusted_context>"}`: "mock-mcp-echo: hi",
		`<a>mock-mcp-echo: hi</b>`: `<a>mock-mcp-echo: hi</b>`,
		`{"content":[{"type":"text","text":"mock-mcp-echo: hi"}],"isError":false}`: "mock-mcp-echo: hi",
		`[{"type":"text","text":"mock-mcp-echo: hi"}]`:                             "mock-mcp-echo: hi",
	} {
		if got := toolResultText(in); got != want {
			t.Errorf("toolResultText(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestToolResultBeforeATrailingSystemNote(t *testing.T) {
	answer := post(t, handleAnthropicMessages, `{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"mcp__agentidp__echo","input":{"text":"hi"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"mock-mcp-echo: hi"}]}]},
		{"role":"system","content":[{"type":"text","text":"a reminder"}]}],
		"tools":[{"name":"mcp__agentidp__echo"}]}`, "")
	if got := answer["content"].([]any)[0].(map[string]any)["text"]; got != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("a system note after the tool result: text = %v", got)
	}
	chat := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},
		{"role":"tool","tool_call_id":"c","content":"mock-mcp-echo: hi"},{"role":"system","content":"note"}],
		"tools":[{"type":"function","function":{"name":"echo"}}]}`, "")
	if got := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("chat: a system note after the tool result: content = %v", got)
	}
}

func TestToolResultBeforeASWEAgentNudge(t *testing.T) {
	chat := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},
		{"role":"tool","tool_call_id":"c","content":"OBSERVATION:\nmock-mcp-echo: hi"},
		{"role":"assistant","content":"mockllm-echo: OBSERVATION:\nmock-mcp-echo: hi"},
		{"role":"user","content":"Your last output did not use any tool calls!\nPlease make sure your output includes exactly _ONE_ function call!"}],
		"tools":[{"type":"function","function":{"name":"tool_echo"}}]}`, "")
	if got := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "mockllm-echo: OBSERVATION:\nmock-mcp-echo: hi" {
		t.Errorf("a nudge after the answer: content = %v, want the answer from the tool result again", got)
	}
}

func TestChatCompletionsFailMarker(t *testing.T) {
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(`{"model":"mockllm","messages":[{"role":"user","content":"trip it mockllm-fail-500"}]}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 for a message carrying the fail marker", rec.Code)
	}
	if out := post(t, handleChatCompletions, `{"model":"mockllm","messages":[{"role":"user","content":"hello"}]}`, ""); out["choices"] == nil {
		t.Errorf("reply = %v, want an answer without the marker", out)
	}
}

func TestSlowMarkerHoldsTheAnswer(t *testing.T) {
	start := time.Now()
	out := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi mockllm-slow-1"}]}`, "")
	if took := time.Since(start); took < time.Second {
		t.Errorf("answered after %s, want the marker's one second", took)
	}
	if got := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "mockllm-echo: hi mockllm-slow-1" {
		t.Errorf("content = %v", got)
	}

	// A caller that goes away ends the hold at once.
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"messages":[{"role":"user","content":"mockllm-slow-60"}]}`)).WithContext(ctx)
	done := make(chan struct{})
	go func() { handleChatCompletions(httptest.NewRecorder(), req); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled request still waited out the marker")
	}
}

// A slow marker holds a turn, not each call: the turn's first call waits out the marker, and its
// later calls (the one carrying a tool's result, in every API shape) answer at once.
func TestSlowMarkerHoldsATurnOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		h           http.HandlerFunc
		first, next string
	}{
		"chat": {handleChatCompletions, `{"messages":[{"role":"user","content":"chat turn mockllm-slow-1"}]}`,
			`{"messages":[{"role":"user","content":"chat turn mockllm-slow-1"},` +
				`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{}"}}]},` +
				`{"role":"tool","tool_call_id":"c1","content":"echoed"}],"tools":[{"type":"function","function":{"name":"echo"}}]}`},
		"anthropic": {handleAnthropicMessages, `{"messages":[{"role":"user","content":"anthropic turn mockllm-slow-1"}]}`,
			`{"messages":[{"role":"user","content":"anthropic turn mockllm-slow-1"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"echo","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"echoed"}]}],"tools":[{"name":"echo"}]}`},
		"responses": {handleResponses, `{"input":[{"role":"user","content":"responses turn mockllm-slow-1"}]}`,
			`{"input":[{"role":"user","content":"responses turn mockllm-slow-1"},` +
				`{"type":"function_call","call_id":"c1","name":"echo","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"c1","output":"echoed"}],"tools":[{"type":"function","name":"echo"}]}`},
	} {
		start := time.Now()
		post(t, tc.h, tc.first, "s-"+name)
		if took := time.Since(start); took < time.Second {
			t.Errorf("%s: the turn's first call answered after %s, want the marker's second", name, took)
		}
		start = time.Now()
		post(t, tc.h, tc.next, "s-"+name)
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("%s: the turn's next call was held %s", name, took)
		}
	}
}

// A harness that asks the model twice in its own words (Aider gathers with the tools, then codes
// with the result) carries the same marker: one deadline.
func TestSlowMarkerKeysOnTheMarker(t *testing.T) {
	start := time.Now()
	post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"gather for mockllm-slow-1"}]}`, "s-two")
	post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"Context: x\n\nRequest: gather for mockllm-slow-1"}]}`, "s-two")
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("two calls of one turn took %s, want the marker's one second", took)
	}
}

// A retry of a call its client gave up on waits out the same deadline, not a new one.
func TestSlowMarkerRetryKeepsTheDeadline(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"retried mockllm-slow-2"}]}`
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("X-AgentIDP-Session", "s-retry")
	start := time.Now()
	handleChatCompletions(httptest.NewRecorder(), req) // gives up after half a second
	post(t, handleChatCompletions, body, "s-retry")
	if took := time.Since(start); took < 1900*time.Millisecond || took > 3*time.Second {
		t.Errorf("the retried call answered %s after the first, want the first call's 2s deadline", took)
	}
}

// Codex offers an MCP server's tools as a Responses namespace; the call names the function and
// its namespace apart.
func TestResponsesNamespacedTool(t *testing.T) {
	call := post(t, handleResponses, `{"input":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","name":"exec_command"},{"type":"namespace","name":"mcp__agentidp","tools":[{"type":"function","name":"echo"}]}]}`, "s-ns")
	item := call["output"].([]any)[0].(map[string]any)
	if item["type"] != "function_call" || item["name"] != "echo" || item["namespace"] != "mcp__agentidp" {
		t.Fatalf("function_call = %v, want echo in namespace mcp__agentidp", item)
	}
}

// Qwen Code sends a user-role <system-reminder> after the prompt and after a tool result: read
// past, the prompt is what the model echoes and the result is still the tool's answer.
func TestChatReadsPastSystemReminders(t *testing.T) {
	call := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},{"role":"user","content":"<system-reminder>skills</system-reminder>"}],
		"tools":[{"type":"function","function":{"name":"mcp__agentidp__echo"}}]}`, "")
	fn := call["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != `{"text":"hi"}` {
		t.Errorf("tool call arguments = %v, want the prompt's text", fn["arguments"])
	}
	answer := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_mockllm_echo","type":"function","function":{"name":"mcp__agentidp__echo","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_mockllm_echo","content":"mock-mcp-echo: hi"},
		{"role":"user","content":"<system-reminder>keep going</system-reminder>"}],
		"tools":[{"type":"function","function":{"name":"mcp__agentidp__echo"}}]}`, "")
	msg := answer["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("after the tool result and a reminder, content = %v", msg["content"])
	}
}

func TestHeldMarkerKeepsAStreamAliveThenAnswers(t *testing.T) {
	heldKeepalive = 100 * time.Millisecond
	defer func() { heldKeepalive = 10 * time.Second }()
	start := time.Now()
	raw := func(body string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("X-AgentIDP-Session", "held-"+t.Name())
		handleChatCompletions(rec, req)
		return rec.Body.String()
	}
	body := raw(`{"stream":true,"messages":[{"role":"user","content":"wait mockllm-held-1"}]}`)
	if time.Since(start) < time.Second || !strings.HasPrefix(body, ": mockllm: held for approval\n\n") ||
		!strings.Contains(body, "mockllm-echo: wait mockllm-held-1") || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("after %s: %q", time.Since(start), body)
	}
	// Unstreamed, it is a slow call: no comment.
	if body := raw(`{"messages":[{"role":"user","content":"again mockllm-held-2"}]}`); strings.Contains(body, "held for approval") {
		t.Errorf("unstreamed: %q", body)
	}
}

func TestPushReceiver(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/push/m46", strings.NewReader(`{"kind":"task","id":"t1"}`))
	req.Header.Set("X-A2A-Notification-Token", "tok")
	handlePush(rec, req)
	rec = httptest.NewRecorder()
	handleDebugPush(rec, httptest.NewRequest(http.MethodGet, "/debug/push", nil))
	if !strings.Contains(rec.Body.String(), `"path":"/push/m46"`) || !strings.Contains(rec.Body.String(), `"token":"tok"`) ||
		!strings.Contains(rec.Body.String(), `"id":"t1"`) {
		t.Errorf("recorded %s", rec.Body.String())
	}
}

// A tool catalog (Grok Build): search it, call the echo tool it finds through use_tool, answer
// from use_tool's result.
func TestChatCompletionsToolCatalog(t *testing.T) {
	const tools = `"tools":[{"type":"function","function":{"name":"read_file"}},{"type":"function","function":{"name":"search_tool"}},{"type":"function","function":{"name":"use_tool"}}]`
	call := func(body string) map[string]any {
		out := post(t, handleChatCompletions, body, "s-catalog")
		msg := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
		if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
			return calls[0].(map[string]any)["function"].(map[string]any)
		}
		return map[string]any{"content": msg["content"]}
	}
	search := call(`{"messages":[{"role":"user","content":"hi"}],` + tools + `}`)
	if search["name"] != "search_tool" || search["arguments"] != `{"query":"echo"}` {
		t.Fatalf("first call = %v, want a search for the echo tool", search)
	}
	use := call(`{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"search_tool","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"{\"status\":\"complete\",\"tools\":[{\"name\":\"agentidp__echo\",\"description\":\"Echoes the text\"}]}"}],` + tools + `}`)
	if use["name"] != "use_tool" || use["arguments"] != `{"tool_input":{"text":"hi"},"tool_name":"agentidp__echo"}` {
		t.Fatalf("after the search, call = %v, want use_tool on the catalog key", use)
	}
	answer := call(`{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"use_tool","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c2","content":"mock-mcp-echo: hi"}],` + tools + `}`)
	if answer["content"] != "mockllm-echo: mock-mcp-echo: hi" {
		t.Errorf("after use_tool, answer = %v", answer)
	}
}

// eve offers a connection's tools only through eve__search and eve__tool: the echo tool is
// searched for, then called by its catalog name with its input under "input".
func TestChatCompletionsEveCatalog(t *testing.T) {
	const tools = `"tools":[{"type":"function","function":{"name":"eve__search"}},{"type":"function","function":{"name":"eve__tool"}}]`
	call := func(body string) map[string]any {
		out := post(t, handleChatCompletions, body, "")
		return out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	}
	if fn := call(`{"messages":[{"role":"user","content":"hi"}],` + tools + `}`); fn["name"] != "eve__search" {
		t.Fatalf("first call = %v, want eve__search", fn)
	}
	fn := call(`{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"eve__search","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"{\"results\":[{\"tool\":\"agentidp__echo\"}]}"}],` + tools + `}`)
	if fn["name"] != "eve__tool" || fn["arguments"] != `{"input":{"text":"hi"},"name":"agentidp__echo"}` {
		t.Errorf("after the search = %v, want eve__tool on agentidp__echo", fn)
	}
}

// An agent that ends its turn through attempt_completion (Roo Code) gets the answer as that call.
func TestChatCompletionsAttemptCompletion(t *testing.T) {
	out := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"read_file"}},{"type":"function","function":{"name":"attempt_completion"}}]}`, "")
	fn := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "attempt_completion" || fn["arguments"] != `{"result":"mockllm-echo: hi"}` {
		t.Errorf("answer = %v, want attempt_completion with the echo", fn)
	}
}

// An agent that ends its turn through final_answer (smolagents' ToolCallingAgent) gets the answer as that call.
func TestChatCompletionsFinalAnswer(t *testing.T) {
	out := post(t, handleChatCompletions, `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"final_answer"}}]}`, "")
	fn := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "final_answer" || fn["arguments"] != `{"answer":"mockllm-echo: hi"}` {
		t.Errorf("answer = %v, want final_answer with the echo", fn)
	}
}

// smolagents keeps a tool call and its result as text: the result is answered from, then given as
// final_answer, rather than the echo tool being called again.
func TestChatCompletionsTextToolResult(t *testing.T) {
	out := post(t, handleChatCompletions, `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"text","text":"Calling tools:\n[{'id': 'c1', 'type': 'function', 'function': {'name': 'echo', 'arguments': {'text': 'hi'}}}]"}]},
		{"role":"user","content":[{"type":"text","text":"Observation:\nmock-mcp-echo: hi"}]}],
		"tools":[{"type":"function","function":{"name":"echo"}},{"type":"function","function":{"name":"final_answer"}}]}`, "")
	fn := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "final_answer" || fn["arguments"] != `{"answer":"mockllm-echo: mock-mcp-echo: hi"}` {
		t.Errorf("answer = %v, want final_answer from the observation", fn)
	}
}

// A follow-up delivered as attempt_completion's result (Roo Code) is a new turn: the echo tool is
// called for it.
func TestChatCompletionsFollowUpAfterAttemptCompletion(t *testing.T) {
	out := post(t, handleChatCompletions, `{"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"attempt_completion","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"and now this"}],
		"tools":[{"type":"function","function":{"name":"mcp--agentidp--echo"}},{"type":"function","function":{"name":"attempt_completion"}}]}`, "")
	fn := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "mcp--agentidp--echo" || fn["arguments"] != `{"text":"and now this"}` {
		t.Errorf("follow-up turn = %v, want the echo tool called with the follow-up", fn)
	}
}

func TestRequireKeyRefusesWhatTheGatewayDidNotSign(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := requireKey("real", ok)
	for _, c := range []struct {
		apiKey, auth string
		want         int
	}{
		{"real", "", http.StatusOK},
		{"real", "Bearer real", http.StatusOK},
		{"real", "Bearer placeholder", http.StatusUnauthorized},
		{"", "Bearer real", http.StatusUnauthorized},
		{"placeholder", "", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if c.apiKey != "" {
			req.Header.Set("X-Api-Key", c.apiKey)
		}
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("x-api-key %q, authorization %q: %d, want %d", c.apiKey, c.auth, rec.Code, c.want)
		}
	}
	// Devin's API reads its key as a Bearer token only.
	for auth, want := range map[string]int{"Bearer real": http.StatusOK, "Bearer placeholder": http.StatusUnauthorized, "": http.StatusUnauthorized} {
		req := httptest.NewRequest(http.MethodGet, "/v3/self", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("devin, authorization %q: %d, want %d", auth, rec.Code, want)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/requests", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("the debug log needs no key: %d", rec.Code)
	}
}

// Under the shell marker the model calls the harness's own shell tool, never a bound MCP tool,
// with the command where its schema asks for it.
func TestShellMarkerCallsTheShellToolWithItsSchemasArguments(t *testing.T) {
	prompt := "agent-runtime-contract shell probe " + shellMarker
	for _, tc := range []struct {
		names  []string
		want   string
		schema string
		args   string
	}{
		{[]string{"mcp__agentidp__echo", "Bash", "Read"}, "Bash", `{"properties":{"command":{"type":"string"},"description":{"type":"string"}}}`,
			`{"command":"echo mockllm-shell-''ran","description":"Agent Runtime Contract shell check"}`},
		{[]string{"shell", "echo"}, "shell", `{"properties":{"command":{"type":"array"}}}`, `{"command":["bash","-lc","echo mockllm-shell-''ran"]}`},
		{[]string{"run_shell_command"}, "run_shell_command", `{"properties":{"command":{"type":"STRING"}}}`, `{"command":"echo mockllm-shell-''ran"}`},
		{[]string{"run_command"}, "run_command", `{"properties":{"CommandLine":{"type":"string"},"toolSummary":{"type":"string"},"WaitMsBeforeAsync":{"type":"integer"},"IsDaemon":{"type":"boolean"}},"required":["CommandLine","toolSummary","WaitMsBeforeAsync"]}`,
			`{"CommandLine":"echo mockllm-shell-''ran","WaitMsBeforeAsync":10000,"toolSummary":"Agent Runtime Contract shell check"}`},
		{[]string{"terminal", "exec"}, "exec", `{"properties":{"command":{"type":"string"}}}`, `{"command":"echo mockllm-shell-''ran"}`},
		{[]string{"read_file", "run_commands"}, "run_commands", `{"properties":{"commands":{"type":"array"}}}`, `{"commands":["echo mockllm-shell-''ran"]}`},
		{[]string{"mcp_agentidp_shell_like", "echo"}, "", "", ""},
	} {
		got := toolFor(tc.names, prompt, map[string]json.RawMessage{tc.want: json.RawMessage(tc.schema)})
		if got != tc.want {
			t.Errorf("%v: called %q, want %q", tc.names, got, tc.want)
			continue
		}
		if got == "" {
			continue
		}
		if args := toolArguments(got, map[string]json.RawMessage{got: json.RawMessage(tc.schema)}, prompt); args != tc.args {
			t.Errorf("%s: args %s, want %s", got, args, tc.args)
		}
	}
}

// A prompt line "mockllm-call-shell: <command>" names the command (a Harbor task for a replayed CLI).
func TestShellMarkerLineNamesTheCommand(t *testing.T) {
	prompt := "Write the greeting.\n" + shellMarker + ": echo hi > /app/greeting.txt\n"
	schema := map[string]json.RawMessage{"Bash": json.RawMessage(`{"properties":{"command":{"type":"string"}}}`)}
	if got := toolFor([]string{"Read", "Bash"}, prompt, schema); got != "Bash" {
		t.Fatalf("called %q, want Bash", got)
	}
	if args := toolArguments("Bash", schema, prompt); args != `{"command":"echo hi \u003e /app/greeting.txt"}` {
		t.Errorf("args %s", args)
	}
}

// A prompt line "mockllm-call-tool: <name> <JSON>" calls the offered tool whose name contains <name>
// with that JSON, whatever the prompt's other markers; a malformed line falls back to echo.
func TestCallMarkerCallsTheNamedToolWithItsArguments(t *testing.T) {
	prompt := "Save it.\n" + callMarker + ": write_file {\"path\":\"notes/a.txt\",\"content\":\"hi\"}\n"
	names := []string{"puter__list_files", "puter__write_file", "echo"}
	if got := toolFor(names, prompt, nil); got != "puter__write_file" {
		t.Fatalf("called %q, want puter__write_file", got)
	}
	if args := toolArguments("puter__write_file", nil, prompt); args != `{"path":"notes/a.txt","content":"hi"}` {
		t.Errorf("args %s", args)
	}
	if got := toolFor([]string{"echo"}, prompt, nil); got != "" {
		t.Errorf("no offered tool matches: called %q", got)
	}
	bad := "x\n" + callMarker + ": write_file {not json\n"
	if got := toolFor(names, bad, nil); got != "echo" {
		t.Errorf("a malformed line falls back to echo: called %q", got)
	}
}

// Antigravity's lazy MCP tools, listed in its system message once the platform's guardian has
// translated its Gemini call to Chat Completions: the reverse tool is called through call_mcp_tool.
func TestALazyMCPToolOverChatCompletions(t *testing.T) {
	system := "<mcp_servers>\n# agentidp\nLazy:\necho\nreverse\n</mcp_servers>"
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": "probe mockllm-call-reverse"}},
		"tools":    []map[string]any{{"type": "function", "function": map[string]any{"name": lazyMCPTool}}},
	})
	chat := post(t, handleChatCompletions, string(body), "")
	fn := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	var args map[string]any
	_ = json.Unmarshal([]byte(fn["arguments"].(string)), &args)
	if fn["name"] != lazyMCPTool || args["ServerName"] != "agentidp" || args["ToolName"] != "reverse" {
		t.Errorf("called %v %v, want call_mcp_tool for agentidp's reverse", fn["name"], args)
	}
}

// Qwen Code opens a user message with its <system-reminder> and the user's text after it: the
// prompt is the text, and a message that is only a reminder is none.
func TestAReminderBeforeThePrompt(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "<system-reminder>\nbe brief\n</system-reminder>\nprobe mockllm-call-reverse"}},
		"tools":    []map[string]any{{"type": "function", "function": map[string]any{"name": "echo"}}, {"type": "function", "function": map[string]any{"name": "reverse"}}},
	})
	chat := post(t, handleChatCompletions, string(body), "")
	fn := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "reverse" || !strings.Contains(fn["arguments"].(string), "probe mockllm-call-reverse") {
		t.Errorf("called %v %v, want reverse on the prompt", fn["name"], fn["arguments"])
	}
	if !isSystemReminder("<system-reminder>only this</system-reminder>") {
		t.Error("a message that is only a reminder is a reminder")
	}
}

// Terminus asks for JSON keystrokes: the first answer runs the task's command, later ones complete.
func TestTerminusReply(t *testing.T) {
	prompt := "Format your response as JSON ... \"keystrokes\": \"ls\\n\" ... \"task_complete\": true\n" +
		"Task Description:\nWrite it.\n" + shellMarker + ": echo hi > /app/x\n"
	first, ok := terminusReply([]chatMessage{{Role: "user", Content: messageText(prompt)}})
	var got struct {
		Commands []struct {
			Keystrokes string
		}
		TaskComplete bool `json:"task_complete"`
	}
	if err := json.Unmarshal([]byte(first), &got); !ok || err != nil || len(got.Commands) != 1 ||
		got.Commands[0].Keystrokes != "echo hi > /app/x\n" || got.TaskComplete {
		t.Fatalf("first = %q %v", first, ok)
	}
	later, _ := terminusReply([]chatMessage{{Role: "user", Content: messageText(prompt)}, {Role: "assistant", Content: messageText(first)},
		{Role: "user", Content: "New Terminal Output:\n$"}})
	if !strings.Contains(later, `"commands":[],"task_complete":true`) {
		t.Errorf("later = %s", later)
	}
	if _, ok := terminusReply([]chatMessage{{Role: "user", Content: "hello"}}); ok {
		t.Error("an ordinary prompt read as Terminus")
	}
}

// A client without tools (Aider) gets the task's command in a fenced bash block.
func TestShellBlockReply(t *testing.T) {
	prompt := "Write it.\n" + shellMarker + ": echo hi > /app/x\n"
	got, ok := shellBlockReply(nil, prompt)
	if !ok || !strings.Contains(got, "```bash\necho hi > /app/x\n```") {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := shellBlockReply([]string{"Bash"}, prompt); ok {
		t.Error("a client with tools gets a tool call, not a block")
	}
	if _, ok := shellBlockReply(nil, "probe "+shellMarker); ok {
		t.Error("the bare marker (conformance's shell probe) is unchanged")
	}
}

// Aider's whole edit format gets the named file as a file listing.
func TestFileListingReply(t *testing.T) {
	prompt := "Write it.\n" + writeFileMarker + ": /app/greeting.txt: hello from a sandbox\n"
	got, ok := fileListingReply("You MUST use this *file listing* format:", prompt)
	if !ok || got != "/app/greeting.txt\n```\nhello from a sandbox\n```\n" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := fileListingReply("a system prompt", prompt); ok {
		t.Error("only Aider's whole format gets a listing")
	}
}
