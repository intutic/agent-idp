package main

// Tool mode and the request log. A harness that calls its bound tools is tested against this
// double the way it would run against a real model: when the request offers a tool whose name
// contains "echo" (mock-mcp's and mock-utcp's one tool, however a framework prefixes it) and
// carries no tool result yet, the reply is a call to that tool with {"text": <last user
// message>}; once the request carries the tool's result, the reply is "mockllm-echo: <result>".
// So a turn that ends in "mockllm-echo: mock-mcp-echo: hi" went model → tool → model. A prompt
// carrying "mockllm-call-reverse" is answered the same way with a call to the offered tool whose
// name contains "reverse" (mock-mcp's second tool), for a policy to refuse; one carrying a line
// "mockllm-call-tool: <name> <JSON>" is answered with a call to the named tool with that JSON. Every
// model request is also logged with the model it named, the x-agentidp-session header it
// carried and the tools it offered (GET /debug/requests), so a conformance check can see what a
// harness sent.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// reverseMarker in a prompt makes the model call the offered tool whose name contains "reverse"
// (mock-mcp's second tool) instead of the echo tool: a call a policy can refuse while echo still
// runs (ARC-22, M52).
const reverseMarker = "mockllm-call-reverse"

// shellMarker in a prompt makes the model call the harness's own shell tool (a coding CLI's Bash,
// shell, run_shell_command, ...) to run `echo <shellRan>`, its arguments built from the tool's
// schema: a call the CLI's own hook gate can hold (ARC-24).
const (
	shellMarker = "mockllm-call-shell"
	shellRan    = "mockllm-shell-ran"
)

// callMarker in a prompt, on a line "mockllm-call-tool: <name> <JSON arguments>", makes the model
// call the first offered tool whose name contains <name> with those arguments: any tool, with the
// arguments a test needs (M65 writes a file through puter-mcp's write_file).
const callMarker = "mockllm-call-tool"

// namedCall is the tool name and JSON arguments a prompt's callMarker line asks for, or ok false.
func namedCall(text string) (name, args string, ok bool) {
	for line := range strings.Lines(text) {
		_, rest, found := strings.Cut(line, callMarker+": ")
		if !found {
			continue
		}
		name, args, _ = strings.Cut(strings.TrimSpace(rest), " ")
		if name == "" || !json.Valid([]byte(args)) {
			return "", "", false
		}
		return name, args, true
	}
	return "", "", false
}

// isShellTool reports whether a tool's name says it runs shell commands.
func isShellTool(name string) bool {
	n := strings.ToLower(name)
	if i := strings.LastIndexAny(n, "/_."); i >= 0 && strings.Contains(n[:i], "mcp") {
		return false // a bound MCP tool, never the CLI's own
	}
	return strings.Contains(n, "bash") || strings.Contains(n, "shell") || n == "terminal" || n == "exec" ||
		strings.HasSuffix(n, "exec_command") || strings.HasSuffix(n, "execute_command") || strings.HasSuffix(n, "run_command") ||
		strings.HasSuffix(n, "run_commands") || strings.HasSuffix(n, "terminal_command")
}

// takesCommand reports whether a tool's JSON Schema has a command property (command, cmd, script,
// commands), as shellArguments fills one.
func takesCommand(schema json.RawMessage) bool {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(schema, &s)
	for _, key := range []string{"command", "cmd", "script", "commands"} {
		if _, ok := s.Properties[key]; ok {
			return true
		}
	}
	return false
}

// shellArguments are a shell tool's arguments, as its JSON Schema asks for them: the command where
// the schema names one (command, cmd, script), as a string or an argv array, or as the one entry of
// a commands list, and a description
// where it has one.
func shellArguments(schema json.RawMessage, text string) string {
	var s struct {
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	_ = json.Unmarshal(schema, &s)
	// The empty quotes keep shellRan out of the command's own text, which a CLI may quote when its
	// hook refuses the call: only its output carries the marker.
	cmd := "echo " + strings.Replace(shellRan, "-ran", "-''ran", 1)
	if c := shellCommand(text); c != "" {
		cmd = c
	}
	args := map[string]any{}
	if _, ok := s.Properties["commands"]; ok {
		args["commands"] = []string{cmd} // a list of whole commands (Cline's run_commands)
	}
	for _, want := range []string{"command", "cmd", "script", "commandline"} {
		for key, p := range s.Properties {
			if len(args) > 0 || !strings.EqualFold(key, want) {
				continue
			}
			if t, _ := p.Type.(string); strings.EqualFold(t, "array") {
				args[key] = []string{"bash", "-lc", cmd}
			} else {
				args[key] = cmd // Antigravity's run_command names it CommandLine
			}
		}
	}
	if len(args) == 0 {
		args["command"] = cmd
	}
	if _, ok := s.Properties["description"]; ok {
		args["description"] = "Agent Runtime Contract shell check"
	}
	// What else the schema requires, by its type (Antigravity's toolSummary, WaitMsBeforeAsync).
	for _, key := range s.Required {
		if _, ok := args[key]; ok {
			continue
		}
		switch t, _ := s.Properties[key].Type.(string); strings.ToLower(t) {
		case "integer", "number":
			args[key] = 10000 // long enough for a command to finish, in milliseconds or seconds
		case "boolean":
			args[key] = false
		default:
			args[key] = "Agent Runtime Contract shell check"
		}
	}
	b, _ := json.Marshal(args)
	return string(b)
}

// shellCommand is the command a prompt names on a line "mockllm-call-shell: <command>" (a Harbor
// task's instruction, so a replayed CLI does the task's work in its sandbox), or "".
func shellCommand(text string) string {
	for line := range strings.Lines(text) {
		if _, cmd, ok := strings.Cut(line, shellMarker+": "); ok {
			return strings.TrimSpace(cmd)
		}
	}
	return ""
}

// toolArguments are the arguments of the model's call to name for a prompt: callMarker's arguments
// for the tool it names, the shell command for a shell tool under shellMarker, else the prompt's
// text.
func toolArguments(name string, schemas map[string]json.RawMessage, text string) string {
	if want, args, ok := namedCall(text); ok && strings.Contains(strings.ToLower(name), strings.ToLower(want)) {
		return args
	}
	if strings.Contains(text, shellMarker) && isShellTool(name) {
		return shellArguments(schemas[name], text)
	}
	return echoArguments(text)
}

// toolWord is the word in the name of the tool the model calls for a prompt: "reverse" when the
// prompt carries reverseMarker, else "echo".
func toolWord(text string) string {
	if strings.Contains(text, reverseMarker) {
		return "reverse"
	}
	return "echo"
}

// toolFor returns the first offered tool whose name contains the prompt's toolWord (or, under
// callMarker, the name it gives; under shellMarker, the first shell tool), or "".
func toolFor(names []string, text string, schemas map[string]json.RawMessage) string {
	if want, _, ok := namedCall(text); ok {
		for _, n := range names {
			if strings.Contains(strings.ToLower(n), strings.ToLower(want)) {
				return n
			}
		}
		return ""
	}
	if strings.Contains(text, shellMarker) {
		// A shell tool that takes a command, before one that does not (OpenClaw's terminal takes
		// actions; its exec, a command).
		for _, n := range names {
			if isShellTool(n) && takesCommand(schemas[n]) {
				return n
			}
		}
		for _, n := range names {
			if isShellTool(n) {
				return n
			}
		}
		return ""
	}
	word := toolWord(text)
	for _, n := range names {
		if strings.Contains(strings.ToLower(n), word) {
			return n
		}
	}
	return ""
}

// smolagentsCall finds the tool named in smolagents' "Calling tools:" text (a Python repr of the calls).
var smolagentsCall = regexp.MustCompile(`'name': '([^']+)'`)

// textToolResult reads a tool call and its result written as text, the way smolagents keeps them
// in the conversation: an assistant message "Calling tools:\n[...]", then a user message
// "Observation:\n<result>". It answers the tool's name and the result.
func textToolResult(messages []chatMessage) (name, result string, ok bool) {
	n := len(messages)
	if n < 2 || messages[n-1].Role != "user" || messages[n-2].Role != "assistant" {
		return "", "", false
	}
	observed, call := string(messages[n-1].Content), string(messages[n-2].Content)
	if !strings.HasPrefix(observed, "Observation:\n") || !strings.HasPrefix(call, "Calling tools:\n") {
		return "", "", false
	}
	if m := smolagentsCall.FindStringSubmatch(call); m != nil {
		name = m[1]
	}
	return name, strings.TrimPrefix(observed, "Observation:\n"), true
}

// calledTool names the tool the call id was a call to, in the assistant messages before a result.
func calledTool(before []chatMessage, id string) string {
	for i := len(before) - 1; i >= 0; i-- {
		for _, c := range before[i].ToolCalls {
			if c.ID == id {
				return c.Function.Name
			}
		}
	}
	return ""
}

// catalogToolName finds the name of a tool containing word in a catalog search's result; the
// caller prefers a catalog key ("<server>__<tool>").
func catalogToolName(word string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)[a-z0-9_.:-]*` + regexp.QuoteMeta(word) + `[a-z0-9_.:-]*`)
}

// catalogCall is the next call when the tools are a catalog (toolCatalogs: Grok Build offers MCP
// tools only through search_tool and use_tool, eve a connection's through eve__search and
// eve__tool, by catalog key): search it for the echo tool, then call that through the catalog's
// call tool; once that has answered, "" and the turn answers from its result. "" too when the
// tools are no catalog, or the search found no echo tool.
func catalogCall(tools []string, hadToolResult bool, answered, result, text string) (string, string) {
	if toolFor(tools, text, nil) != "" {
		return "", ""
	}
	var cat *toolCatalog
	for i := range toolCatalogs {
		if slices.Contains(tools, toolCatalogs[i].search) && slices.Contains(tools, toolCatalogs[i].use) {
			cat = &toolCatalogs[i]
		}
	}
	if cat == nil {
		return "", ""
	}
	if !hadToolResult {
		return cat.search, fmt.Sprintf(`{"query":%q}`, toolWord(text))
	}
	if answered != cat.search {
		return "", ""
	}
	found := catalogToolName(toolWord(text)).FindAllString(result, -1)
	name := ""
	for _, f := range found {
		if strings.Contains(f, "__") {
			name = f
			break
		}
	}
	if name == "" && len(found) > 0 {
		name = found[0]
	}
	if name == "" {
		return "", ""
	}
	b, _ := json.Marshal(map[string]any{cat.nameArg: name, cat.inputArg: map[string]string{"text": text}})
	return cat.use, string(b)
}

// A toolCatalog is a client's pair of tools that stand for the tools it defers: one searches
// them, the other calls one by name, with its input under inputArg.
type toolCatalog struct{ search, use, nameArg, inputArg string }

// toolCatalogs are Grok Build's (search_tool, use_tool) and eve's (eve__search, eve__tool, which
// stand for every tool of an MCP connection).
var toolCatalogs = []toolCatalog{
	{"search_tool", "use_tool", "tool_name", "tool_input"},
	{"eve__search", "eve__tool", "name", "input"},
}

// toolResultText reads a tool result the way a model would: frameworks wrap a tool's return
// value in their own envelope (Google ADK sends {"result": "..."}, Cline the MCP result whole,
// Continue its content list), so an MCP CallToolResult or content list is read as its text and a JSON object whose only value is a string as that
// string; and a result wrapped in one tag (Gemini CLI marks a
// tool's output <untrusted_context>) is read as what the tag holds.
func toolResultText(result string) string {
	var call struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	// An MCP CallToolResult passed through whole (Cline), or only its content list (Continue).
	if json.Unmarshal([]byte(result), &call.Content) != nil && json.Unmarshal([]byte(result), &call) != nil {
		call.Content = nil
	}
	if len(call.Content) > 0 {
		var text strings.Builder
		for _, c := range call.Content {
			if c.Type == "text" {
				text.WriteString(c.Text)
			}
		}
		if text.Len() > 0 {
			result = text.String()
		}
	}
	var obj map[string]any
	if json.Unmarshal([]byte(result), &obj) == nil && len(obj) == 1 {
		for _, v := range obj {
			if s, ok := v.(string); ok {
				result = s
			}
		}
	}
	if m := wrappingTag.FindStringSubmatch(strings.TrimSpace(result)); m != nil && m[1] == m[3] {
		return strings.TrimSpace(m[2])
	}
	return result
}

var wrappingTag = regexp.MustCompile(`(?s)^<([a-z_]+)>(.*)</([a-z_]+)>$`)

// echoArguments is the tool call's arguments: the text to echo.
func echoArguments(text string) string {
	b, _ := json.Marshal(map[string]string{"text": text})
	return string(b)
}

// newCallID is a tool call's id: fresh for every call, as a real provider's are. A fixed id made a
// conversation's second tool call look like its first to a client that tracks calls by id
// (Claude Code waited on it forever, found 2026-10-24); results are matched by position, not id.
func newCallID() string { return "call_mockllm_echo_" + strconvNano() }

// loggedRequest is one model request as the log keeps it.
type loggedRequest struct {
	Time          time.Time `json:"time"`
	API           string    `json:"api"`
	Model         string    `json:"model"`
	Session       string    `json:"session"`
	Tools         []string  `json:"tools"`
	HadToolResult bool      `json:"hadToolResult"`
	// Messages is how many messages the request carried: the conversation the harness sent.
	Messages int `json:"messages,omitempty"`
	// InputTypes are a Responses API request's input item types, in order, for reading what a
	// bridge (LiteLLM) sent.
	InputTypes []string `json:"inputTypes,omitempty"`
	// Called is the tool the answer called, when it called one: which of several offered tools a
	// probe reached (a conformance check names that one in its policy).
	Called string `json:"called,omitempty"`
}

// noteCall records, on r's session's latest logged request, the tool the answer to it calls.
func noteCall(r *http.Request, name string) {
	requestLog.Lock()
	defer requestLog.Unlock()
	session := r.Header.Get("X-AgentIDP-Session")
	for i := len(requestLog.entries) - 1; i >= 0; i-- {
		if requestLog.entries[i].Session == session {
			requestLog.entries[i].Called = name
			return
		}
	}
}

var requestLog = struct {
	sync.Mutex
	entries []loggedRequest
}{}

const requestLogSize = 500

func logRequest(r *http.Request, api, model string, tools []string, hadToolResult bool, inputTypes ...string) {
	logRequestMessages(r, api, model, tools, hadToolResult, 0, inputTypes...)
}

func logRequestMessages(r *http.Request, api, model string, tools []string, hadToolResult bool, messages int, inputTypes ...string) {
	requestLog.Lock()
	defer requestLog.Unlock()
	requestLog.entries = append(requestLog.entries, loggedRequest{
		Time: time.Now(), API: api, Model: model, Session: r.Header.Get("X-AgentIDP-Session"), Tools: tools, HadToolResult: hadToolResult,
		Messages: messages, InputTypes: inputTypes,
	})
	if n := len(requestLog.entries); n > requestLogSize {
		requestLog.entries = requestLog.entries[n-requestLogSize:]
	}
}

// handleDebugRequests serves the request log, newest last; ?session= narrows it to one session.
func handleDebugRequests(w http.ResponseWriter, r *http.Request) {
	session := r.URL.Query().Get("session")
	requestLog.Lock()
	out := make([]loggedRequest, 0, len(requestLog.entries))
	for _, e := range requestLog.entries {
		if session == "" || e.Session == session {
			out = append(out, e)
		}
	}
	requestLog.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// sseWriter writes server-sent events, flushing after each.
func sseWriter(w http.ResponseWriter) func(event string, body any) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	return func(event string, body any) {
		b, _ := json.Marshal(body)
		if event != "" {
			_, _ = w.Write([]byte("event: " + event + "\n"))
		}
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// writeChatToolCall answers a chat completion with one call to the echo tool, as JSON or as the
// SSE chunks a streaming client assembles tool calls from.
func writeChatToolCall(w http.ResponseWriter, model, name, arguments string, stream bool) {
	id := "mockllm-" + strconvNano()
	callID := newCallID()
	call := map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls",
				"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}}}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
		return
	}
	event := sseWriter(w)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	indexed := map[string]any{"index": 0, "id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
	event("", chunk(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{indexed}}, nil))
	final := chunk(map[string]any{}, "tool_calls")
	final["usage"] = map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
	event("", final)
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

func strconvNano() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }

// anthropicToolResult returns the text of a tool_result block in an Anthropic user message, and
// whether it has one. A tool result's content is a string or a list of text blocks.
func anthropicToolResult(content json.RawMessage) (string, bool) {
	var blocks []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(content, &blocks); err != nil {
		return "", false
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		var text string
		if err := json.Unmarshal(b.Content, &text); err == nil {
			return text, true
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		_ = json.Unmarshal(b.Content, &parts)
		for _, p := range parts {
			text += p.Text
		}
		return text, true
	}
	return "", false
}

// writeAnthropicToolUse answers an Anthropic Messages request with one tool_use block calling
// the echo tool, as JSON or as the event stream Claude Code reads.
func writeAnthropicToolUse(w http.ResponseWriter, model, name, args string, stream bool) {
	id := "msg_mockllm_" + strconvNano()
	callID := "toolu_mockllm_" + strconvNano()
	input := map[string]any{}
	_ = json.Unmarshal([]byte(args), &input)
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": model,
			"content":     []any{map[string]any{"type": "tool_use", "id": callID, "name": name, "input": input}},
			"stop_reason": "tool_use", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
		return
	}
	event := sseWriter(w)
	event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
		"stop_reason": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 0}}})
	event("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "tool_use", "id": callID, "name": name, "input": map[string]any{}}})
	event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": args}})
	event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 1}})
	event("message_stop", map[string]any{"type": "message_stop"})
}

// responsesToolResult returns the output of the function_call_output answering the input's last
// function_call, and whether there is one. Items after it are ignored: an Anthropic-format client
// sends a tool_result with text beside it in one user turn (Claude Code's reminders), which
// LiteLLM v1.104 bridges as the function_call_output followed by a user message, where v1.97 sent
// the output last.
func responsesToolResult(raw json.RawMessage) (string, bool) {
	var items []struct {
		Type   string          `json:"type"`
		Output json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return "", false
	}
	lastCall := -1
	for i, it := range items {
		if it.Type == "function_call" {
			lastCall = i
		}
	}
	found := -1
	for i := lastCall + 1; i < len(items); i++ {
		if items[i].Type == "function_call_output" {
			found = i
		}
	}
	if found < 0 {
		return "", false
	}
	last := items[found]
	var text string
	if err := json.Unmarshal(last.Output, &text); err != nil {
		var t messageText
		_ = t.UnmarshalJSON(last.Output)
		text = string(t)
	}
	return text, true
}

// writeResponsesFunctionCall answers a Responses API request with one function_call item
// calling the echo tool, as JSON or as its event stream.
func writeResponsesFunctionCall(w http.ResponseWriter, model, name, arguments string, stream bool) {
	now := time.Now()
	id := "resp_mockllm_" + strconvNano()
	callID := newCallID()
	namespace, fn, namespaced := strings.Cut(name, "/") // a namespaced function (responsesToolNames)
	if !namespaced {
		namespace, fn = "", name
	}
	item := map[string]any{"type": "function_call", "id": "fc_mockllm", "call_id": callID, "name": fn,
		"arguments": arguments, "status": "completed"}
	if namespace != "" {
		item["namespace"] = namespace
	}
	response := func(status string, output []any) map[string]any {
		return map[string]any{"id": id, "object": "response", "created_at": now.Unix(), "status": status, "model": model, "output": output,
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response("completed", []any{item}))
		return
	}
	write := sseWriter(w)
	seq := 0
	event := func(name string, body map[string]any) {
		body["type"] = name
		body["sequence_number"] = seq
		seq++
		write(name, body)
	}
	started := map[string]any{"type": "function_call", "id": "fc_mockllm", "call_id": callID, "name": fn, "arguments": "", "status": "in_progress"}
	if namespace != "" {
		started["namespace"] = namespace
	}
	event("response.created", map[string]any{"response": response("in_progress", []any{})})
	event("response.output_item.added", map[string]any{"output_index": 0, "item": started})
	event("response.function_call_arguments.delta", map[string]any{"item_id": "fc_mockllm", "output_index": 0, "delta": arguments})
	event("response.function_call_arguments.done", map[string]any{"item_id": "fc_mockllm", "output_index": 0, "arguments": arguments})
	event("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	event("response.completed", map[string]any{"response": response("completed", []any{item})})
}

// isCatalogSearch reports whether name is a catalog's search tool.
func isCatalogSearch(name string) bool {
	for _, c := range toolCatalogs {
		if c.search == name {
			return true
		}
	}
	return false
}
