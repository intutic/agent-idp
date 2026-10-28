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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The Intutic proxy does not serve the Gemini API (it refuses /v1beta), so behind it the guardian
// translates a Gemini harness's generateContent and streamGenerateContent calls (Gemini CLI,
// Antigravity) to Chat Completions, which the proxy governs and the router serves for any model,
// and translates each answer back. Gemini's thought signatures, which a Gemini 3 model needs
// echoed with its function calls, travel as the router (LiteLLM) carries them in Chat
// Completions: on a tool call's provider_specific_fields.thought_signature, or appended to its id
// as __thought__<signature>. Gemini's other calls (countTokens, the model list) are no model's
// answer: the guardian sends them to the router through its relay, past the proxy.

const (
	geminiPathPrefix  = "/v1beta/models/"
	geminiThoughtSep  = "__thought__"
	geminiChatPath    = "/v1/chat/completions"
	geminiGenerate    = "generateContent"
	geminiStreamCall  = "streamGenerateContent"
	geminiDefaultRole = "user"
)

// geminiCall is one Gemini model call the guardian is translating.
type geminiCall struct {
	model string
	// stream: streamGenerateContent; sse: as server-sent events (?alt=sse), else one JSON array.
	stream, sse bool
}

// geminiGeneration is the call r makes when it is a Gemini generateContent or
// streamGenerateContent, and ok; any other Gemini API call (countTokens, the model list) is
// gemini without ok.
func geminiGeneration(r *http.Request) (call geminiCall, gemini, ok bool) {
	if !strings.HasPrefix(r.URL.Path, "/v1beta/") {
		return geminiCall{}, false, false
	}
	rest, _ := strings.CutPrefix(r.URL.Path, geminiPathPrefix)
	model, method, found := strings.Cut(rest, ":")
	if !found || r.Method != http.MethodPost || (method != geminiGenerate && method != geminiStreamCall) {
		return geminiCall{}, true, false
	}
	return geminiCall{model: model, stream: method == geminiStreamCall, sse: r.URL.Query().Get("alt") == "sse"}, true, true
}

// Gemini's request shape, as much of it as has a Chat Completions counterpart.
type (
	geminiInRequest struct {
		Contents          []geminiContent  `json:"contents"`
		SystemInstruction *geminiContent   `json:"systemInstruction,omitempty"`
		Tools             []geminiTool     `json:"tools,omitempty"`
		ToolConfig        *geminiToolCfg   `json:"toolConfig,omitempty"`
		GenerationConfig  *geminiGenConfig `json:"generationConfig,omitempty"`
	}
	geminiContent struct {
		Role  string           `json:"role,omitempty"`
		Parts []geminiFullPart `json:"parts"`
	}
	geminiFullPart struct {
		Text             string          `json:"text,omitempty"`
		Thought          bool            `json:"thought,omitempty"`
		ThoughtSignature string          `json:"thoughtSignature,omitempty"`
		FunctionCall     *geminiFnCall   `json:"functionCall,omitempty"`
		FunctionResponse *geminiFnResult `json:"functionResponse,omitempty"`
		InlineData       *struct {
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"inlineData,omitempty"`
	}
	geminiFnCall struct {
		ID   string          `json:"id,omitempty"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args,omitempty"`
	}
	geminiFnResult struct {
		ID       string          `json:"id,omitempty"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response,omitempty"`
	}
	geminiTool struct {
		FunctionDeclarations []struct {
			Name                 string          `json:"name"`
			Description          string          `json:"description,omitempty"`
			Parameters           json.RawMessage `json:"parameters,omitempty"`
			ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
		} `json:"functionDeclarations,omitempty"`
	}
	geminiToolCfg struct {
		FunctionCallingConfig *struct {
			Mode                 string   `json:"mode,omitempty"`
			AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
		} `json:"functionCallingConfig,omitempty"`
	}
	geminiGenConfig struct {
		Temperature        *float64        `json:"temperature,omitempty"`
		TopP               *float64        `json:"topP,omitempty"`
		MaxOutputTokens    *int            `json:"maxOutputTokens,omitempty"`
		StopSequences      []string        `json:"stopSequences,omitempty"`
		ResponseMimeType   string          `json:"responseMimeType,omitempty"`
		ResponseSchema     json.RawMessage `json:"responseSchema,omitempty"`
		ResponseJSONSchema json.RawMessage `json:"responseJsonSchema,omitempty"`
		ThinkingConfig     *struct {
			ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
			ThinkingLevel   string `json:"thinkingLevel,omitempty"`
			IncludeThoughts bool   `json:"includeThoughts,omitempty"`
		} `json:"thinkingConfig,omitempty"`
	}
)

// Chat Completions' request shape, the parts this translation writes.
type (
	chatMessage struct {
		Role       string         `json:"role"`
		Content    any            `json:"content,omitempty"`
		ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
		ToolCallID string         `json:"tool_call_id,omitempty"`
	}
	chatToolCall struct {
		Index                  *int           `json:"index,omitempty"`
		ID                     string         `json:"id,omitempty"`
		Type                   string         `json:"type,omitempty"`
		Function               chatFunction   `json:"function"`
		ProviderSpecificFields map[string]any `json:"provider_specific_fields,omitempty"`
	}
	chatFunction struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	}
)

// geminiToChat translates a generateContent request body to a Chat Completions one for call.
func geminiToChat(call geminiCall, body []byte) ([]byte, error) {
	var in geminiInRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("reading the Gemini request: %w", err)
	}
	out := map[string]any{"model": call.model, "messages": geminiMessages(in)}
	if tools := geminiTools(in.Tools); len(tools) > 0 {
		out["tools"] = tools
		if choice := geminiToolChoice(in.ToolConfig); choice != nil {
			out["tool_choice"] = choice
		}
	}
	if in.GenerationConfig != nil {
		geminiGeneration2Chat(*in.GenerationConfig, out)
	}
	if call.stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(out)
}

// geminiMessages are a Gemini request's system instruction and contents as Chat Completions
// messages. A functionResponse names its call by id when the client gave one, else by its
// function's name: the earliest call of that name not yet answered.
func geminiMessages(in geminiInRequest) []chatMessage {
	var messages []chatMessage
	if in.SystemInstruction != nil {
		if text := geminiText(in.SystemInstruction.Parts); text != "" {
			messages = append(messages, chatMessage{Role: "system", Content: text})
		}
	}
	pending := map[string][]string{}
	n := 0
	for _, c := range in.Contents {
		if c.Role == "model" {
			if msg, ok := geminiModelMessage(c.Parts, pending, &n); ok {
				messages = append(messages, msg)
			}
			// Antigravity sends a call's response in a model-role content, after the call.
			for _, p := range c.Parts {
				if p.FunctionResponse != nil {
					messages = append(messages, geminiToolMessage(p.FunctionResponse, pending))
				}
			}
			continue
		}
		var parts []any
		for _, p := range c.Parts {
			switch {
			case p.FunctionResponse != nil:
				messages = append(messages, geminiToolMessage(p.FunctionResponse, pending))
			case p.InlineData != nil && strings.HasPrefix(p.InlineData.MimeType, "image/"):
				parts = append(parts, map[string]any{"type": "image_url",
					"image_url": map[string]any{"url": "data:" + p.InlineData.MimeType + ";base64," + p.InlineData.Data}})
			case !p.Thought && p.Text != "":
				parts = append(parts, map[string]any{"type": "text", "text": p.Text})
			}
		}
		if len(parts) > 0 {
			messages = append(messages, chatMessage{Role: "user", Content: parts})
		}
	}
	return messages
}

// geminiToolMessage is a functionResponse as a tool message, answering the call it names by id,
// or else the earliest pending call to its function.
func geminiToolMessage(r *geminiFnResult, pending map[string][]string) chatMessage {
	id := r.ID
	if q := pending[r.Name]; id == "" && len(q) > 0 {
		id, pending[r.Name] = q[0], q[1:]
	} else if id != "" {
		pending[r.Name] = without(q, id)
	}
	return chatMessage{Role: "tool", ToolCallID: id, Content: geminiResultText(r.Response)}
}

// geminiModelMessage is a model-role content as an assistant message: its text (thoughts left
// out) and its function calls, each named in pending until answered; ok is false for an empty one.
func geminiModelMessage(parts []geminiFullPart, pending map[string][]string, n *int) (chatMessage, bool) {
	msg := chatMessage{Role: "assistant"}
	var text strings.Builder
	for _, p := range parts {
		switch {
		case p.FunctionCall != nil:
			id := p.FunctionCall.ID
			if id == "" {
				*n++
				id = fmt.Sprintf("call_gemini_%d", *n)
			}
			pending[p.FunctionCall.Name] = append(pending[p.FunctionCall.Name], id)
			tc := chatToolCall{ID: id, Type: "function", Function: chatFunction{Name: p.FunctionCall.Name, Arguments: jsonOrEmpty(p.FunctionCall.Args)}}
			if p.ThoughtSignature != "" {
				tc.ProviderSpecificFields = map[string]any{"thought_signature": p.ThoughtSignature}
			}
			msg.ToolCalls = append(msg.ToolCalls, tc)
		case !p.Thought && p.Text != "":
			text.WriteString(p.Text)
		}
	}
	if text.Len() > 0 {
		msg.Content = text.String()
	}
	return msg, msg.Content != nil || len(msg.ToolCalls) > 0
}

// geminiTools are a request's function declarations as Chat Completions tools; Gemini's built-in
// tools (Google Search, code execution) have no counterpart and are left out.
func geminiTools(in []geminiTool) []any {
	var tools []any
	for _, t := range in {
		for _, f := range t.FunctionDeclarations {
			params := f.ParametersJSONSchema
			if len(params) == 0 {
				params = lowerSchemaTypes(f.Parameters)
			}
			fn := map[string]any{"name": f.Name, "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}
			if f.Description != "" {
				fn["description"] = f.Description
			}
			if len(params) > 0 {
				fn["parameters"] = params
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
	}
	return tools
}

// geminiGeneration2Chat sets out's generation parameters from Gemini's generationConfig.
func geminiGeneration2Chat(g geminiGenConfig, out map[string]any) {
	if g.Temperature != nil {
		out["temperature"] = *g.Temperature
	}
	if g.TopP != nil {
		out["top_p"] = *g.TopP
	}
	if g.MaxOutputTokens != nil {
		out["max_tokens"] = *g.MaxOutputTokens
	}
	if len(g.StopSequences) > 0 {
		out["stop"] = g.StopSequences
	}
	switch schema := firstNonEmpty(g.ResponseJSONSchema, lowerSchemaTypes(g.ResponseSchema)); {
	case len(schema) > 0:
		out["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": schema}}
	case g.ResponseMimeType == "application/json":
		out["response_format"] = map[string]any{"type": "json_object"}
	}
	if effort := geminiReasoningEffort(&g); effort != "" {
		out["reasoning_effort"] = effort
	}
}

// geminiToolChoice is functionCallingConfig as a tool_choice, or nil for the default (AUTO).
func geminiToolChoice(cfg *geminiToolCfg) any {
	if cfg == nil || cfg.FunctionCallingConfig == nil {
		return nil
	}
	switch strings.ToUpper(cfg.FunctionCallingConfig.Mode) {
	case "NONE":
		return "none"
	case "ANY":
		if names := cfg.FunctionCallingConfig.AllowedFunctionNames; len(names) == 1 {
			return map[string]any{"type": "function", "function": map[string]any{"name": names[0]}}
		}
		return "required"
	}
	return nil
}

// geminiReasoningEffort is thinkingConfig as a reasoning_effort, the router's way to ask a model
// to think (and a Gemini model to send thought signatures): "" when it asks for none.
func geminiReasoningEffort(g *geminiGenConfig) string {
	t := g.ThinkingConfig
	if t == nil {
		return ""
	}
	if level := strings.ToLower(t.ThinkingLevel); level == "low" || level == "medium" || level == "high" {
		return level
	}
	switch {
	case t.ThinkingBudget == nil:
		if t.IncludeThoughts {
			return "medium"
		}
		return ""
	case *t.ThinkingBudget == 0:
		return ""
	case *t.ThinkingBudget < 0 || *t.ThinkingBudget > 8192:
		return "high"
	case *t.ThinkingBudget <= 1024:
		return "low"
	default:
		return "medium"
	}
}

// lowerSchemaTypes is a Gemini schema (OpenAPI's subset, "type": "OBJECT") as the JSON Schema Chat
// Completions takes ("type": "object").
func lowerSchemaTypes(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if s, ok := val.(string); ok && k == "type" {
					t[k] = strings.ToLower(s)
				} else {
					t[k] = walk(val)
				}
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		}
		return x
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		return raw
	}
	return out
}

// Chat Completions' answer, the parts this translation reads.
type (
	chatAnswer struct {
		Model   string `json:"model"`
		Choices []struct {
			Message      chatAnswerMsg `json:"message"`
			Delta        chatAnswerMsg `json:"delta"`
			FinishReason *string       `json:"finish_reason"`
		} `json:"choices"`
		Usage *chatUsage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	chatAnswerMsg struct {
		Content          *string        `json:"content"`
		ReasoningContent *string        `json:"reasoning_content"`
		ToolCalls        []chatToolCall `json:"tool_calls"`
	}
	chatUsage struct {
		PromptTokens            int `json:"prompt_tokens"`
		CompletionTokens        int `json:"completion_tokens"`
		TotalTokens             int `json:"total_tokens"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
)

// chatToGemini translates a Chat Completions answer to a GenerateContentResponse, and an error
// answer to Gemini's error shape (status kept).
func chatToGemini(status int, body []byte) []byte {
	var a chatAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return geminiError(status, strings.TrimSpace(string(body)))
	}
	if status >= http.StatusBadRequest || a.Error != nil {
		msg := strings.TrimSpace(string(body))
		if a.Error != nil && a.Error.Message != "" {
			msg = a.Error.Message
		}
		return geminiError(status, msg)
	}
	var parts []map[string]any
	finish := "STOP"
	if len(a.Choices) > 0 {
		m := a.Choices[0].Message
		if m.ReasoningContent != nil && *m.ReasoningContent != "" {
			parts = append(parts, map[string]any{"text": *m.ReasoningContent, "thought": true})
		}
		if m.Content != nil && *m.Content != "" {
			parts = append(parts, map[string]any{"text": *m.Content})
		}
		for _, tc := range m.ToolCalls {
			parts = append(parts, geminiCallPart(tc))
		}
		finish = geminiFinish(a.Choices[0].FinishReason)
	}
	out := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": orEmpty(parts)},
		"finishReason": finish, "index": 0}}}
	if a.Usage != nil {
		out["usageMetadata"] = geminiUsage(a.Usage)
	}
	if a.Model != "" {
		out["modelVersion"] = a.Model
	}
	raw, _ := json.Marshal(out)
	return raw
}

// geminiCallPart is a tool call as a functionCall part, its thought signature beside it.
func geminiCallPart(tc chatToolCall) map[string]any {
	id, signature := tc.ID, ""
	if s, ok := tc.ProviderSpecificFields["thought_signature"].(string); ok {
		signature = s
	}
	if base, sig, ok := strings.Cut(id, geminiThoughtSep); ok {
		id = base
		if signature == "" {
			signature = sig
		}
	}
	var args any = map[string]any{}
	if strings.TrimSpace(tc.Function.Arguments) != "" {
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			args = map[string]any{"arguments": tc.Function.Arguments}
		}
	}
	call := map[string]any{"name": tc.Function.Name, "args": args}
	if id != "" {
		call["id"] = id
	}
	part := map[string]any{"functionCall": call}
	if signature != "" {
		part["thoughtSignature"] = signature
	}
	return part
}

func geminiFinish(reason *string) string {
	if reason == nil {
		return "STOP"
	}
	switch *reason {
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	}
	return "STOP"
}

func geminiUsage(u *chatUsage) map[string]any {
	m := map[string]any{"promptTokenCount": u.PromptTokens, "candidatesTokenCount": u.CompletionTokens, "totalTokenCount": u.TotalTokens}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		m["thoughtsTokenCount"] = u.CompletionTokensDetails.ReasoningTokens
	}
	return m
}

// geminiError is Gemini's error body for status.
func geminiError(status int, message string) []byte {
	names := map[int]string{400: "INVALID_ARGUMENT", 401: "UNAUTHENTICATED", 403: "PERMISSION_DENIED", 404: "NOT_FOUND",
		409: "ABORTED", 429: "RESOURCE_EXHAUSTED", 500: "INTERNAL", 502: "UNAVAILABLE", 503: "UNAVAILABLE", 504: "DEADLINE_EXCEEDED"}
	name := names[status]
	if name == "" {
		name = "UNKNOWN"
	}
	raw, _ := json.Marshal(map[string]any{"error": map[string]any{"code": status, "message": message, "status": name}})
	return raw
}

// geminiStream translates a Chat Completions event stream to Gemini's: each text delta a chunk as
// it comes, the tool calls (whose arguments stream in pieces) one chunk when they are whole, and a
// last chunk with the finish reason and the usage. SSE comments (the Intutic proxy's refusal
// marker, which the guardian has read by then) are dropped: Gemini's clients parse every line as
// JSON. Without sse, the chunks are one JSON array, written at the end.
type geminiStream struct {
	src    io.ReadCloser
	call   geminiCall
	out    bytes.Buffer
	lines  *bufio.Reader
	calls  []*chatToolCall
	finish *string
	usage  *chatUsage
	model  string
	array  []json.RawMessage
	done   bool
}

func newGeminiStream(src io.ReadCloser, call geminiCall) *geminiStream {
	return &geminiStream{src: src, call: call, lines: bufio.NewReaderSize(src, 64<<10)}
}

func (s *geminiStream) Close() error { return s.src.Close() }

func (s *geminiStream) Read(p []byte) (int, error) {
	for s.out.Len() == 0 && !s.done {
		line, err := s.lines.ReadBytes('\n')
		if len(line) > 0 {
			s.line(bytes.TrimRight(line, "\r\n"))
		}
		if err != nil {
			s.end()
		}
	}
	if s.out.Len() == 0 {
		return 0, io.EOF
	}
	return s.out.Read(p)
}

func (s *geminiStream) line(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("[DONE]")) {
		s.end()
		return
	}
	var a chatAnswer
	if json.Unmarshal(data, &a) != nil {
		return
	}
	if a.Model != "" {
		s.model = a.Model
	}
	if a.Usage != nil {
		s.usage = a.Usage
	}
	if a.Error != nil {
		s.emit(json.RawMessage(geminiError(http.StatusInternalServerError, a.Error.Message)))
		return
	}
	for _, c := range a.Choices {
		var parts []map[string]any
		if d := c.Delta.ReasoningContent; d != nil && *d != "" {
			parts = append(parts, map[string]any{"text": *d, "thought": true})
		}
		if d := c.Delta.Content; d != nil && *d != "" {
			parts = append(parts, map[string]any{"text": *d})
		}
		for _, tc := range c.Delta.ToolCalls {
			s.addCall(tc)
		}
		if len(parts) > 0 {
			s.emitParts(parts, "")
		}
		if c.FinishReason != nil {
			s.finish = c.FinishReason
		}
	}
}

// addCall merges a streamed tool-call delta into the call it continues (by index, else the last).
func (s *geminiStream) addCall(d chatToolCall) {
	var tc *chatToolCall
	if d.Index != nil {
		for len(s.calls) <= *d.Index {
			s.calls = append(s.calls, &chatToolCall{})
		}
		tc = s.calls[*d.Index]
	} else if d.ID != "" || len(s.calls) == 0 {
		tc = &chatToolCall{}
		s.calls = append(s.calls, tc)
	} else {
		tc = s.calls[len(s.calls)-1]
	}
	if d.ID != "" {
		tc.ID = d.ID
	}
	if d.Function.Name != "" {
		tc.Function.Name = d.Function.Name
	}
	tc.Function.Arguments += d.Function.Arguments
	for k, v := range d.ProviderSpecificFields {
		if tc.ProviderSpecificFields == nil {
			tc.ProviderSpecificFields = map[string]any{}
		}
		tc.ProviderSpecificFields[k] = v
	}
}

func (s *geminiStream) end() {
	if s.done {
		return
	}
	s.done = true
	var parts []map[string]any
	for _, tc := range s.calls {
		if tc.Function.Name != "" {
			parts = append(parts, geminiCallPart(*tc))
		}
	}
	s.emitParts(parts, geminiFinish(s.finish))
	if !s.call.sse {
		s.out.WriteString("[")
		for i, c := range s.array {
			if i > 0 {
				s.out.WriteString(",")
			}
			s.out.Write(c)
		}
		s.out.WriteString("]")
	}
}

func (s *geminiStream) emitParts(parts []map[string]any, finish string) {
	cand := map[string]any{"content": map[string]any{"role": "model", "parts": orEmpty(parts)}, "index": 0}
	chunk := map[string]any{"candidates": []any{cand}}
	if finish != "" {
		cand["finishReason"] = finish
		if s.usage != nil {
			chunk["usageMetadata"] = geminiUsage(s.usage)
		}
		if s.model != "" {
			chunk["modelVersion"] = s.model
		}
	}
	raw, _ := json.Marshal(chunk)
	s.emit(raw)
}

func (s *geminiStream) emit(chunk json.RawMessage) {
	if !s.call.sse {
		s.array = append(s.array, chunk)
		return
	}
	s.out.WriteString("data: ")
	s.out.Write(chunk)
	s.out.WriteString("\n\n")
}

func geminiText(parts []geminiFullPart) string {
	var b strings.Builder
	for _, p := range parts {
		if !p.Thought && p.Text != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// geminiResultText is a functionResponse's response as a tool message's text: its output (or
// content) when that is a string, else the JSON.
func geminiResultText(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"output", "content", "result"} {
			if s, ok := m[k].(string); ok && len(m) == 1 {
				return s
			}
		}
	}
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

func jsonOrEmpty(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "{}"
	}
	return string(raw)
}

func firstNonEmpty(xs ...json.RawMessage) json.RawMessage {
	for _, x := range xs {
		if len(x) > 0 {
			return x
		}
	}
	return nil
}

func orEmpty(parts []map[string]any) []map[string]any {
	if parts == nil {
		return []map[string]any{}
	}
	return parts
}

func without(ids []string, id string) []string {
	for i, x := range ids {
		if x == id {
			return append(append([]string{}, ids[:i]...), ids[i+1:]...)
		}
	}
	return ids
}
