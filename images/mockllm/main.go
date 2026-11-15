// Command mockllm is a deterministic, OpenAI-compatible chat-completions server used only
// in kind/CI e2e tests, so ManagedAgent adapters (kagent, LiteLLM/guardian, ...) can be
// exercised end-to-end without real provider keys. It implements just enough of the API
// surface for that: POST /v1/chat/completions (JSON, or SSE when stream=true), the Anthropic
// Messages, OpenAI Responses and Gemini generateContent equivalents, GET /v1/models, and
// Anthropic's Managed Agents sessions (managed.go), and Devin's sessions (devin.go).
//
// Response content is derived deterministically from the request (last user message,
// echoed back with a fixed prefix) so e2e assertions can check for known substrings without
// depending on any external model's actual behavior. Offered an echo tool, it calls it
// instead, and answers with the tool's result once it has one (tools.go).
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// systemText is a Chat Completions request's system messages' text.
func systemText(messages []chatMessage) string {
	var b strings.Builder
	for _, m := range messages {
		if m.Role == "system" {
			b.WriteString(string(m.Content))
		}
	}
	return b.String()
}

type chatMessage struct {
	Role       string      `json:"role"`
	Content    messageText `json:"content"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

// messageText is an OpenAI chat message's content: a plain string, or (as agent frameworks
// such as OpenHands send it) an array of typed parts whose "text" parts are concatenated.
// A real provider accepts both, so a test double for one must too.
type messageText string

func (t *messageText) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = messageText(s)
		return nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(b, &parts); err != nil {
		return fmt.Errorf("content must be a string or an array of parts: %w", err)
	}
	var out string
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text", "":
			out += p.Text
		}
	}
	*t = messageText(out)
	return nil
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	// Stream selects server-sent-event chunks (OpenAI's streaming shape). kagent 1.0's Go ADK
	// always streams its chat completions; found live (2026-09-23) that LiteLLM fronting a
	// non-streaming upstream re-emits the reply as a single chunk with an EMPTY delta, so the
	// agent completed every turn with no text at all. Honouring stream=true here is what makes
	// the kagent-v1 lane's echo visible; every non-streaming client is unaffected.
	Stream bool `json:"stream"`
	Tools  []struct {
		Function struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

type chatCompletionChoice struct {
	Index        int         `json:"index"`
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []chatCompletionChoice `json:"choices"`
	Usage   usage                  `json:"usage"`
}

const echoPrefix = "mockllm-echo: "

// failMarker in the last user message makes the call fail with HTTP 500: a real upstream error,
// answered at once, for specs of what the platform does with failing model calls (M14's
// error-rate breaker). Scaling mockllm to zero instead leaves the router retrying an unreachable
// upstream for tens of seconds per call (LiteLLM v1.104).
const failMarker = "mockllm-fail-500"

// slowMarker "mockllm-slow-<seconds>" in the last user message makes a turn of a known length,
// for the conformance checks of cancel and of turns longer than the old CLI caps (ARC-15,
// ARC-16): the first call carrying it in a session sets a deadline that many seconds (at most half
// an hour) away, and every call carrying the same marker in that session is answered at that
// deadline, or when its caller goes away. So a turn lasts the marker's length however many model
// calls it makes (an agent loop, a tool's result, a harness that asks twice in its own words), and a call its client
// gave up on and retried still waits out the same deadline. Calls within the marker's length after
// the deadline are that turn's later calls and are answered at once; a call after that starts a
// new turn.
//
// "mockllm-held-<seconds>" is the same turn, answered the way the platform's guardian answers a
// call it holds for approval (ARC-18): a call that asks for a stream gets its 200 and
// event-stream headers at once, then an SSE comment every heldKeepalive until the deadline, then
// its events. A harness whose client cannot read past comments, or drops a stream that is quiet
// in between, fails it.
//
// The session header does not reach mockllm through LiteLLM, so on the platform every call with
// the same marker is one turn: specs that run turns at once each use a marker of their own.
var slowMarker = regexp.MustCompile(`mockllm-(slow|held)-([0-9]+)`)

var heldKeepalive = 10 * time.Second // a var for tests

var slowTurns = struct {
	sync.Mutex
	deadlines map[string]time.Time
}{deadlines: map[string]time.Time{}}

// holdIfSlow waits out a slow or held marker in text; false when the caller went away first.
func holdIfSlow(w http.ResponseWriter, r *http.Request, text string, stream bool) bool {
	m := slowMarker.FindStringSubmatch(text)
	if m == nil {
		return true
	}
	secs, _ := strconv.Atoi(m[2])
	now := time.Now()
	key := r.Header.Get("X-AgentIDP-Session") + "\x00" + m[0]
	hold := time.Duration(min(secs, 1800)) * time.Second
	slowTurns.Lock()
	deadline, ok := slowTurns.deadlines[key]
	if !ok || now.After(deadline.Add(hold)) {
		deadline = now.Add(hold)
		slowTurns.deadlines[key] = deadline
		for k, d := range slowTurns.deadlines {
			if now.Sub(d) > time.Hour {
				delete(slowTurns.deadlines, k)
			}
		}
	}
	slowTurns.Unlock()
	var tick <-chan time.Time
	if m[1] == "held" && stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		t := time.NewTicker(heldKeepalive)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-time.After(time.Until(deadline)):
			return true
		case <-r.Context().Done():
			return false
		case <-tick:
			_, _ = io.WriteString(w, ": mockllm: held for approval\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}
}

// isSystemReminder reports a client's own note to the model, sent in a user message
// (Claude Code's and Qwen Code's <system-reminder>, Roo Code's <environment_details> after a tool
// result, DeepSeek dsh's runtime context after the prompt), which is not the user speaking.
func isSystemReminder(text string) bool {
	text = withoutLeadingReminders(text)
	for _, note := range []string{"<system-reminder>", "<environment_details>", "Current runtime context."} {
		if text == "" || strings.HasPrefix(text, note) {
			return true
		}
	}
	return false
}

// withoutLeadingReminders is a user message without the <system-reminder> blocks it opens with:
// Qwen Code puts its reminder before the user's own text in the same message.
func withoutLeadingReminders(text string) string {
	text = strings.TrimSpace(text)
	for strings.HasPrefix(text, "<system-reminder>") {
		_, rest, ok := strings.Cut(text, "</system-reminder>")
		if !ok {
			break
		}
		text = strings.TrimSpace(rest)
	}
	return text
}

// sweAgentNudge opens the message SWE-agent sends when a reply has no tool call
// (sweagent/tools/parsing.py FunctionCallingParser.error_message).
const sweAgentNudge = "Your last output did not use any tool calls!"

// completionTools are the tools an agent ends its turn through, each with its answer's argument.
var completionTools = []struct{ name, arg string }{{"attempt_completion", "result"}, {"final_answer", "answer"}}

func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req chatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}

	lastUser := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" && !isSystemReminder(string(req.Messages[i].Content)) {
			lastUser = withoutLeadingReminders(string(req.Messages[i].Content))
			break
		}
	}
	if strings.Contains(lastUser, failMarker) {
		http.Error(w, `{"error":{"message":"mockllm: forced upstream failure","type":"server_error"}}`, http.StatusInternalServerError)
		return
	}
	var tools []string
	schemas := map[string]json.RawMessage{}
	for _, t := range req.Tools {
		tools = append(tools, t.Function.Name)
		schemas[t.Function.Name] = t.Function.Parameters
	}
	// The conversation so far ends in a tool result when its last message that is not a system
	// note (some clients append one after the result) is a tool message. SWE-agent answers a reply
	// without a tool call with a nudge to call one; the nudge and the answer it follows are read
	// past, so the model answers from the result again instead of calling the tool anew. Qwen Code
	// appends a user-role <system-reminder> after a tool result, which is read past the same way.
	toolResult, hadToolResult, answered := "", false, ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "system" {
			continue
		}
		if req.Messages[i].Role == "user" && strings.HasPrefix(string(req.Messages[i].Content), sweAgentNudge) {
			i-- // the answer the nudge replies to
			continue
		}
		if req.Messages[i].Role == "user" && isSystemReminder(string(req.Messages[i].Content)) && i > 0 && req.Messages[i-1].Role == "tool" {
			continue
		}
		if req.Messages[i].Role == "tool" {
			toolResult, hadToolResult = string(req.Messages[i].Content), true
			answered = calledTool(req.Messages[:i], req.Messages[i].ToolCallID)
		}
		if name, result, ok := textToolResult(req.Messages[:i+1]); ok {
			toolResult, hadToolResult, answered = result, true, name
		}
		break
	}
	// A reply to attempt_completion is the user's next message (Roo Code delivers a follow-up turn
	// as that tool's result): a new turn, not a result to answer from.
	if hadToolResult && answered == "attempt_completion" {
		lastUser, hadToolResult, answered = toolResultText(toolResult), false, ""
	}
	logRequestMessages(r, "chat.completions", req.Model, tools, hadToolResult, len(req.Messages))
	if !holdIfSlow(w, r, lastUser, req.Stream) {
		return
	}

	model := req.Model
	if model == "" {
		model = "mockllm"
	}
	if reply, ok := terminusReply(req.Messages); ok {
		writeChatText(w, model, reply, req.Stream)
		return
	}
	if reply, ok := fileListingReply(systemText(req.Messages)+lastUser, lastUser); ok && len(tools) == 0 {
		writeChatText(w, model, reply, req.Stream)
		return
	}
	if reply, ok := shellBlockReply(tools, lastUser); ok {
		writeChatText(w, model, reply, req.Stream)
		return
	}
	if name := toolFor(tools, lastUser, schemas); name != "" && !hadToolResult {
		noteCall(r, name)
		writeChatToolCall(w, model, name, toolArguments(name, schemas, lastUser), req.Stream)
		return
	}
	if name, args := catalogCall(tools, hadToolResult, answered, toolResult, lastUser); name != "" {
		writeChatToolCall(w, model, name, args, req.Stream)
		return
	}
	// Antigravity's lazy MCP tools, in its system message once the platform's guardian has
	// translated its Gemini call to Chat Completions.
	if server, lazy := lazyMCPToolFor(systemText(req.Messages), toolWord(lastUser)); lazy != "" && !hadToolResult &&
		slices.Contains(tools, lazyMCPTool) {
		noteCall(r, lazyMCPTool)
		b, _ := json.Marshal(lazyMCPArgs(server, lazy, lastUser))
		writeChatToolCall(w, model, lazyMCPTool, string(b), req.Stream)
		return
	}
	if hadToolResult && !isCatalogSearch(answered) { // a catalog search that found no echo tool is no answer
		lastUser = toolResultText(toolResult)
	}
	// An agent that ends a turn only through a tool (Roo Code's attempt_completion, smolagents'
	// final_answer, which their system prompts tell the model to call) gets its answer that way.
	for _, done := range completionTools {
		if slices.Contains(tools, done.name) {
			b, _ := json.Marshal(map[string]string{done.arg: echoPrefix + lastUser})
			writeChatToolCall(w, model, done.name, string(b), req.Stream)
			return
		}
	}

	writeChatText(w, model, echoPrefix+lastUser, req.Stream)
}

// writeChatText answers a chat completion with text.
func writeChatText(w http.ResponseWriter, model, text string, stream bool) {
	resp := chatCompletionResponse{
		ID:      "mockllm-" + fmt.Sprint(time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []chatCompletionChoice{
			{
				Index:        0,
				Message:      chatMessage{Role: "assistant", Content: messageText(text)},
				FinishReason: "stop",
			},
		},
		Usage: usage{
			PromptTokens:     len(text) / 4,
			CompletionTokens: len(text) / 4,
			TotalTokens:      len(text) / 2,
		},
	}

	if stream {
		writeStream(w, resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("encode response: %v", err)
	}
}

// writeStream emits resp as OpenAI-style SSE: a role chunk, one content chunk with the whole
// reply, a finish chunk carrying usage, then [DONE].
func writeStream(w http.ResponseWriter, resp chatCompletionResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	chunk := func(delta map[string]any, finish string, withUsage bool) {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		} else {
			choice["finish_reason"] = nil
		}
		body := map[string]any{"id": resp.ID, "object": "chat.completion.chunk", "created": resp.Created, "model": resp.Model, "choices": []any{choice}}
		if withUsage {
			body["usage"] = resp.Usage
		}
		b, _ := json.Marshal(body)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	chunk(map[string]any{"role": "assistant", "content": ""}, "", false)
	chunk(map[string]any{"content": resp.Choices[0].Message.Content}, "", false)
	chunk(map[string]any{}, resp.Choices[0].FinishReason, true)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func handleModels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mockllm","object":"model"},{"id":"mockllm-embed","object":"model"}]}`))
}

// embeddingDimension is the width of mockllm's deterministic embeddings (M20b): a
// bag-of-words hash of the lowercased tokens into embeddingDimension buckets, L2-normalised.
// Two texts sharing words are close regardless of word order; a substring match is not what
// ranks them — which is what a vector-search gate needs from a test double.
const embeddingDimension = 64

type embeddingsRequest struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

// handleEmbeddings answers the OpenAI embeddings shape for a string or a list of strings.
func handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req embeddingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}
	var inputs []string
	var one string
	if err := json.Unmarshal(req.Input, &one); err == nil {
		inputs = []string{one}
	} else if err := json.Unmarshal(req.Input, &inputs); err != nil {
		http.Error(w, "input must be a string or a list of strings", http.StatusBadRequest)
		return
	}
	data := make([]map[string]any, len(inputs))
	tokens := 0
	for i, text := range inputs {
		vec, n := embed(text)
		tokens += n
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": vec}
	}
	model := req.Model
	if model == "" {
		model = "mockllm-embed"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list", "data": data, "model": model,
		"usage": map[string]int{"prompt_tokens": tokens, "total_tokens": tokens},
	})
}

// embed hashes each lowercased token into a bucket and normalises the counts.
func embed(text string) ([]float64, int) {
	vec := make([]float64, embeddingDimension)
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	for _, tok := range fields {
		h := uint32(2166136261)
		for i := 0; i < len(tok); i++ {
			h = (h ^ uint32(tok[i])) * 16777619
		}
		vec[h%embeddingDimension]++
	}
	var norm float64
	for _, v := range vec {
		norm += v * v
	}
	if norm > 0 {
		norm = math.Sqrt(norm)
		for i := range vec {
			vec[i] /= norm
		}
	}
	return vec, len(fields)
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func main() {
	addr := ":8000"
	if v := os.Getenv("MOCKLLM_ADDR"); v != "" {
		addr = v
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", handleChatCompletions)
	mux.HandleFunc("/v1/messages", handleAnthropicMessages)
	mux.HandleFunc("/v1/responses", handleResponses)
	mux.HandleFunc("/v1/embeddings", handleEmbeddings)
	mux.HandleFunc("/v1/models", handleModels)
	mux.HandleFunc("/v1beta/models/", handleGemini)
	mux.HandleFunc("POST /v1/agents", handleManagedAgents)
	mux.HandleFunc("POST /v1/agents/{id}", handleManagedAgents)
	mux.HandleFunc("POST /v1/environments", handleManagedEnvironments)
	mux.HandleFunc("POST /v1/sessions", handleManagedSessions)
	mux.HandleFunc("/v1/sessions/{id}/events", handleManagedEvents)
	mux.HandleFunc("GET /v1/sessions/{id}/events/stream", handleManagedStream)
	devinRoutes(mux)
	mux.HandleFunc("/debug/requests", handleDebugRequests)
	mux.HandleFunc("POST /push/", handlePush)
	mux.HandleFunc("GET /debug/push", handleDebugPush)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/", logUnhandled)

	// A model vendor's double (M51): every API call must carry MOCKLLM_REQUIRE_KEY, which only
	// the agent's egress gateway holds, and the double speaks TLS (h2 too) with the pair in
	// MOCKLLM_TLS_CERT and MOCKLLM_TLS_KEY.
	var handler http.Handler = mux
	if key := os.Getenv("MOCKLLM_REQUIRE_KEY"); key != "" {
		handler = requireKey(key, mux)
	}
	cert, key := os.Getenv("MOCKLLM_TLS_CERT"), os.Getenv("MOCKLLM_TLS_KEY")
	log.Printf("mockllm listening on %s (tls %v)", addr, cert != "")
	var err error
	if cert != "" {
		err = http.ListenAndServeTLS(addr, cert, key, handler) //nolint:gosec // dev-only test server, no timeouts needed
	} else {
		err = http.ListenAndServe(addr, handler) //nolint:gosec // dev-only test server, no timeouts needed
	}
	log.Fatal(err)
}

// requireKey refuses an API call that does not carry key as a vendor's client would: in
// X-Api-Key, and as a Bearer token in Authorization when it sends one; on Devin's API, only as a
// Bearer token. Health and debug paths are the test's own.
func requireKey(key string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/debug/") {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		refused := r.Header.Get("X-Api-Key") != key || (auth != "" && auth != "Bearer "+key)
		if strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/v1"), "/v3/") {
			refused = auth != "Bearer "+key
		}
		if refused {
			log.Printf("mockllm: refused %s %s: not the vendor's key", r.Method, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// logUnhandled is a logged 404, so a client that speaks an API this double lacks names the path
// it wanted.
func logUnhandled(w http.ResponseWriter, r *http.Request) {
	log.Printf("mockllm: no handler for %s %s", r.Method, r.URL.Path)
	http.NotFound(w, r)
}

// anthropicMessagesRequest is the Anthropic Messages API request shape (the subset an echo
// needs): content is either a string or a list of typed blocks.
type anthropicMessagesRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Stream bool `json:"stream"`
	Tools  []struct {
		Name        string          `json:"name"`
		InputSchema json.RawMessage `json:"input_schema"`
	} `json:"tools"`
}

// handleAnthropicMessages serves POST /v1/messages in the Anthropic Messages format: the same
// echo, for harnesses whose client speaks Anthropic's API (Claude Code's CLI, pointed at this
// server through ANTHROPIC_BASE_URL, or LiteLLM's /v1/messages pass-through in a cluster).
// Streaming answers the minimal event sequence such clients wait for.
func handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req anthropicMessagesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}
	lastUser := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != "user" {
			continue
		}
		var text string
		if err := json.Unmarshal(req.Messages[i].Content, &text); err != nil {
			var blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(req.Messages[i].Content, &blocks); err == nil {
				for _, b := range blocks {
					if b.Type == "text" {
						text += b.Text
					}
				}
			}
		}
		lastUser = text
		break
	}
	model := req.Model
	if model == "" {
		model = "mockllm"
	}
	var tools []string
	schemas := map[string]json.RawMessage{}
	for _, t := range req.Tools {
		tools = append(tools, t.Name)
		schemas[t.Name] = t.InputSchema
	}
	// Claude Code appends a system note after a tool result, so read the last message that is
	// not one (found running harness-claudecode: it looped, calling the tool again every turn).
	toolResult, hadToolResult := "", false
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "system" {
			continue
		}
		if req.Messages[i].Role == "user" {
			toolResult, hadToolResult = anthropicToolResult(req.Messages[i].Content)
		}
		break
	}
	logRequest(r, "anthropic.messages", req.Model, tools, hadToolResult)
	if !holdIfSlow(w, r, lastUser, req.Stream) {
		return
	}
	if name := toolFor(tools, lastUser, schemas); name != "" && !hadToolResult {
		noteCall(r, name)
		writeAnthropicToolUse(w, model, name, toolArguments(name, schemas, lastUser), req.Stream)
		return
	}
	if hadToolResult {
		lastUser = toolResultText(toolResult)
	}
	reply := echoPrefix + lastUser
	id := "msg_mockllm_" + fmt.Sprint(time.Now().UnixNano())
	usageIn, usageOut := len(lastUser)/4, len(reply)/4
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		event := func(name string, body map[string]any) {
			b, _ := json.Marshal(body)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
			"stop_reason": nil, "usage": map[string]any{"input_tokens": usageIn, "output_tokens": 0}}})
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": reply}})
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": usageOut}})
		event("message_stop", map[string]any{"type": "message_stop"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model,
		"content":     []any{map[string]any{"type": "text", "text": reply}},
		"stop_reason": "end_turn", "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": usageIn, "output_tokens": usageOut},
	})
}

// responsesRequest is the OpenAI Responses API request shape (the subset an echo needs): input
// is a plain string or a list of items whose content is a string or a list of typed parts.
type responsesRequest struct {
	Model  string          `json:"model"`
	Input  json.RawMessage `json:"input"`
	Stream bool            `json:"stream"`
	Tools  []responsesTool `json:"tools"`
}

// responsesTool is one offered tool: a function, or a namespace grouping functions (Codex offers
// each MCP server's tools as one namespace, "mcp__<server>"), whose functions a call names with
// the namespace beside the function's name.
type responsesTool struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
	Tools      []responsesTool `json:"tools"`
}

// responsesToolSchemas are the offered functions' parameter schemas, by responsesToolNames' names.
func responsesToolSchemas(tools []responsesTool) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, t := range tools {
		if t.Type == "namespace" {
			for _, f := range t.Tools {
				out[t.Name+"/"+f.Name] = f.Parameters
			}
			continue
		}
		out[t.Name] = t.Parameters
	}
	return out
}

// responsesToolNames lists the offered functions, a namespace's as "<namespace>/<name>".
func responsesToolNames(tools []responsesTool) []string {
	var names []string
	for _, t := range tools {
		if t.Type == "namespace" {
			for _, f := range t.Tools {
				names = append(names, t.Name+"/"+f.Name)
			}
			continue
		}
		names = append(names, t.Name)
	}
	return names
}

// lastUserInput pulls the last user turn's text out of a Responses API input.
func lastUserInput(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var items []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return ""
	}
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Role != "user" {
			continue
		}
		var t messageText
		if err := t.UnmarshalJSON(items[i].Content); err == nil {
			return string(t)
		}
		return ""
	}
	return ""
}

// handleResponses serves POST /v1/responses in the OpenAI Responses API format: the same echo,
// because that is the API LiteLLM (v1.97) bridges Anthropic-format /v1/messages calls to for
// an openai/ model — Claude Code's CLI behind the guardian reaches this double that way — and
// the API real OpenAI-compatible servers (OpenAI, vLLM) serve beside chat completions.
func handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req responsesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}
	model := req.Model
	if model == "" {
		model = "mockllm"
	}
	lastUser := lastUserInput(req.Input)
	tools := responsesToolNames(req.Tools)
	toolResult, hadToolResult := responsesToolResult(req.Input)
	logRequest(r, "responses", req.Model, tools, hadToolResult, responsesInputTypes(req.Input)...)
	if !holdIfSlow(w, r, lastUser, req.Stream) {
		return
	}
	if name := toolFor(tools, lastUser, responsesToolSchemas(req.Tools)); name != "" && !hadToolResult {
		noteCall(r, name)
		writeResponsesFunctionCall(w, model, name, toolArguments(name, responsesToolSchemas(req.Tools), lastUser), req.Stream)
		return
	}
	if hadToolResult {
		lastUser = toolResultText(toolResult)
	}
	reply := echoPrefix + lastUser
	now := time.Now()
	id := "resp_mockllm_" + fmt.Sprint(now.UnixNano())
	itemID := "msg_mockllm_" + fmt.Sprint(now.UnixNano())
	usage := map[string]any{"input_tokens": len(lastUser) / 4, "output_tokens": len(reply) / 4, "total_tokens": (len(lastUser) + len(reply)) / 4}
	part := map[string]any{"type": "output_text", "text": reply, "annotations": []any{}}
	item := map[string]any{"type": "message", "id": itemID, "status": "completed", "role": "assistant", "content": []any{part}}
	response := func(status string, output []any, withUsage bool) map[string]any {
		body := map[string]any{"id": id, "object": "response", "created_at": now.Unix(), "status": status, "model": model, "output": output}
		if withUsage {
			body["usage"] = usage
		}
		return body
	}
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		seq := 0
		event := func(name string, body map[string]any) {
			body["type"] = name
			body["sequence_number"] = seq
			seq++
			b, _ := json.Marshal(body)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		emptyItem := map[string]any{"type": "message", "id": itemID, "status": "in_progress", "role": "assistant", "content": []any{}}
		event("response.created", map[string]any{"response": response("in_progress", []any{}, false)})
		event("response.in_progress", map[string]any{"response": response("in_progress", []any{}, false)})
		event("response.output_item.added", map[string]any{"output_index": 0, "item": emptyItem})
		event("response.content_part.added", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		event("response.output_text.delta", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "delta": reply})
		event("response.output_text.done", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "text": reply})
		event("response.content_part.done", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "part": part})
		event("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		event("response.completed", map[string]any{"response": response("completed", []any{item}, true)})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response("completed", []any{item}, true))
}

// responsesInputTypes lists a Responses API input's item types (a message's as type/role).
func responsesInputTypes(raw json.RawMessage) []string {
	var items []struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		t := it.Type
		if t == "" {
			t = "message"
		}
		if it.Role != "" {
			t += "/" + it.Role
		}
		out = append(out, t)
	}
	return out
}

// pushed is every push notification mockllm received as an A2A push receiver (POST /push/<name>),
// for the specs of the platform's push delivery: the path, the token and credentials it
// carried, and the event.
var pushed = struct {
	sync.Mutex
	got []map[string]any
}{}

func handlePush(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var event any
	_ = json.Unmarshal(body, &event)
	pushed.Lock()
	pushed.got = append(pushed.got, map[string]any{"path": r.URL.Path, "token": r.Header.Get("X-A2A-Notification-Token"),
		"authorization": r.Header.Get("Authorization"), "event": event})
	pushed.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func handleDebugPush(w http.ResponseWriter, _ *http.Request) {
	pushed.Lock()
	defer pushed.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"pushed": pushed.got})
}
