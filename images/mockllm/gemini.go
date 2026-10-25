package main

// The Gemini API (generateContent): the same echo, for a harness whose client speaks only
// Gemini's API (Gemini CLI, pointed at this server through GOOGLE_GEMINI_BASE_URL). In a cluster
// LiteLLM serves this API itself and calls this server's chat completions; locally, the
// conformance run points the harness here. POST /v1beta/models/<model>:generateContent answers
// JSON; :streamGenerateContent answers server-sent events with ?alt=sse (what Gemini's SDKs ask
// for), or else one JSON array of the same chunks. Offered an echo tool (a functionDeclaration),
// the reply is a functionCall to it; once the request carries its functionResponse, the reply is
// "mockllm-echo: <result>".

import (
	"encoding/json"
	"fmt"
	"net/http"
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
	Contents []struct {
		Role  string       `json:"role"`
		Parts []geminiPart `json:"parts"`
	} `json:"contents"`
	Tools []struct {
		FunctionDeclarations []struct {
			Name string `json:"name"`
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
	for _, t := range req.Tools {
		for _, f := range t.FunctionDeclarations {
			tools = append(tools, f.Name)
		}
	}
	lastUser, toolResult, hadToolResult := "", "", false
	for i := len(req.Contents) - 1; i >= 0; i-- {
		c := req.Contents[i]
		if c.Role == "model" {
			continue
		}
		text, result, isResult := geminiParts(c.Parts)
		if i == len(req.Contents)-1 && isResult {
			toolResult, hadToolResult = result, true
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
	if name := echoTool(tools); name != "" && !hadToolResult {
		part = map[string]any{"functionCall": map[string]any{"id": newCallID(), "name": name, "args": map[string]any{"text": lastUser}}}
	} else {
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
