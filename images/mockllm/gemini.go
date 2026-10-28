package main

// The Gemini API (generateContent): the same echo, for a harness whose client speaks only
// Gemini's API (Gemini CLI, pointed at this server through GOOGLE_GEMINI_BASE_URL). In a cluster
// LiteLLM serves this API itself and calls this server's chat completions; locally, the
// conformance run points the harness here. POST /v1beta/models/<model>:generateContent answers
// JSON; :streamGenerateContent answers server-sent events with ?alt=sse (what Gemini's SDKs ask
// for), or else one JSON array of the same chunks. Offered an echo tool (a functionDeclaration),
// the reply is a functionCall to it; once the request carries its functionResponse, the reply is
// "mockllm-echo: <result>". An agent that offers its MCP servers' tools through one generic tool
// (Antigravity's call_mcp_tool, the servers' tools listed in its system instruction) gets the call
// made through that tool.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

type geminiPart struct {
	Text             string          `json:"text,omitempty"`
	FunctionResponse *geminiResponse `json:"functionResponse,omitempty"`
}

type geminiResponse struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type geminiRequest struct {
	SystemInstruction *struct {
		Parts []geminiPart `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string       `json:"role"`
		Parts []geminiPart `json:"parts"`
	} `json:"contents"`
	Tools []struct {
		FunctionDeclarations []struct {
			Name                 string          `json:"name"`
			Parameters           json.RawMessage `json:"parameters"`
			ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
		} `json:"functionDeclarations"`
	} `json:"tools"`
}

// handleGemini serves /v1beta/models/<model>:<method>.
func handleGemini(w http.ResponseWriter, r *http.Request) {
	model, method, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1beta/models/"), ":")
	if !ok || (method != "generateContent" && method != "streamGenerateContent") {
		logUnhandled(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req geminiRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}
	var tools []string
	schemas := map[string]json.RawMessage{}
	for _, t := range req.Tools {
		for _, f := range t.FunctionDeclarations {
			tools = append(tools, f.Name)
			schemas[f.Name] = f.ParametersJSONSchema
			if len(schemas[f.Name]) == 0 {
				schemas[f.Name] = f.Parameters
			}
		}
	}
	lastUser, toolResult, hadToolResult := "", "", false
	for i := len(req.Contents) - 1; i >= 0; i-- {
		c := req.Contents[i]
		text, result, isResult := geminiParts(c.Parts)
		if i == len(req.Contents)-1 && isResult { // Antigravity sends it in a model-role content
			toolResult, hadToolResult = result, true
		}
		if c.Role == "model" {
			continue
		}
		if text != "" && !isSystemReminder(text) {
			lastUser = text
			break
		}
	}
	stream := method == "streamGenerateContent"
	logRequest(r, "gemini.generateContent", model, tools, hadToolResult)
	if strings.Contains(lastUser, failMarker) {
		http.Error(w, `{"error":{"code":500,"message":"mockllm: forced upstream failure","status":"INTERNAL"}}`, http.StatusInternalServerError)
		return
	}
	if !holdIfSlow(w, r, lastUser, stream) {
		return
	}
	var part map[string]any
	var system strings.Builder
	if req.SystemInstruction != nil {
		for _, p := range req.SystemInstruction.Parts {
			system.WriteString(p.Text)
		}
	}
	server, lazy := lazyMCPToolFor(system.String(), toolWord(lastUser))
	switch {
	case hadToolResult:
	case toolFor(tools, lastUser, schemas) != "":
		name := toolFor(tools, lastUser, schemas)
		noteCall(r, name)
		var args map[string]any
		_ = json.Unmarshal([]byte(toolArguments(name, schemas, lastUser)), &args)
		part = map[string]any{"functionCall": map[string]any{"id": newCallID(), "name": name, "args": args}}
	case lazy != "" && slices.Contains(tools, lazyMCPTool):
		noteCall(r, lazyMCPTool)
		part = map[string]any{"functionCall": map[string]any{"id": newCallID(), "name": lazyMCPTool, "args": lazyMCPArgs(server, lazy, lastUser)}}
	}
	if part == nil {
		if hadToolResult {
			lastUser = toolResultText(toolResult)
		}
		part = map[string]any{"text": echoPrefix + lastUser}
	}
	reply := map[string]any{
		"candidates": []any{map[string]any{"index": 0, "finishReason": "STOP",
			"content": map[string]any{"role": "model", "parts": []any{part}}}},
		"usageMetadata": map[string]any{"promptTokenCount": len(lastUser)/4 + 1, "candidatesTokenCount": 1,
			"totalTokenCount": len(lastUser)/4 + 2},
		"modelVersion": model,
	}
	switch {
	case !stream:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	case r.URL.Query().Get("alt") == "sse":
		sseWriter(w)("", reply)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{reply})
	}
}

// lazyMCPTool is the one tool Antigravity offers its MCP servers' tools through.
const lazyMCPTool = "call_mcp_tool"

// lazyMCPArgs are lazyMCPTool's arguments: the server, the tool and its input.
func lazyMCPArgs(server, tool, text string) map[string]any {
	return map[string]any{"ServerName": server, "ToolName": tool, "Arguments": map[string]any{"text": text}}
}

// lazyMCPToolFor finds the tool whose name contains word (toolWord's: echo, or reverse) among the
// MCP servers a system instruction (or, translated to Chat Completions, a system message) lists the way Antigravity does ("# <server>", then
// "Eager:"/"Lazy:" and a tool name a line, in its <mcp_servers> section), and answers its server
// and name.
func lazyMCPToolFor(system, word string) (server, tool string) {
	section, _, _ := strings.Cut(system, "</mcp_servers>")
	if i := strings.LastIndex(section, "<mcp_servers>"); i >= 0 {
		section = section[i:]
	}
	current := ""
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "# ") && !strings.Contains(line, "<"):
			current = strings.TrimPrefix(line, "# ")
		case current == "" || line == "" || strings.ContainsAny(line, " <:`"):
		case strings.Contains(strings.ToLower(line), word):
			return current, line
		}
	}
	return "", ""
}

// geminiParts reads a content's parts: its last text part (Gemini CLI opens a conversation's
// first message with a part of its own, its session context, before the user's), and the result
// of a functionResponse in it.
func geminiParts(parts []geminiPart) (text, result string, isResult bool) {
	for _, p := range parts {
		if p.Text != "" {
			text = p.Text
		}
		if p.FunctionResponse != nil {
			result, isResult = geminiResult(p.FunctionResponse.Response), true
		}
	}
	return text, result, isResult
}

// geminiResult is a functionResponse's response as text: Gemini's clients wrap a tool's output
// in an object ({"output": "..."}), which toolResultText unwraps; a bare string stays itself.
func geminiResult(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}
