// Command mockllm is a deterministic, OpenAI-compatible chat-completions server used only
// in kind/CI e2e tests, so ManagedAgent adapters (kagent, LiteLLM/guardian, ...) can be
// exercised end-to-end without real provider keys. It implements just enough of the API
// surface for that: POST /v1/chat/completions (non-streaming) and GET /v1/models.
//
// Response content is derived deterministically from the request (last user message,
// echoed back with a fixed prefix) so e2e assertions can check for known substrings without
// depending on any external model's actual behavior.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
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
		if req.Messages[i].Role == "user" {
			lastUser = req.Messages[i].Content
			break
		}
	}

	model := req.Model
	if model == "" {
		model = "mockllm"
	}

	resp := chatCompletionResponse{
		ID:      "mockllm-" + fmt.Sprint(time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []chatCompletionChoice{
			{
				Index:        0,
				Message:      chatMessage{Role: "assistant", Content: echoPrefix + lastUser},
				FinishReason: "stop",
			},
		},
		Usage: usage{
			PromptTokens:     len(lastUser) / 4,
			CompletionTokens: (len(echoPrefix) + len(lastUser)) / 4,
			TotalTokens:      (len(echoPrefix) + 2*len(lastUser)) / 4,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("encode response: %v", err)
	}
}

func handleModels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mockllm","object":"model"}]}`))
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
	mux.HandleFunc("/v1/models", handleModels)
	mux.HandleFunc("/healthz", handleHealthz)

	log.Printf("mockllm listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil { //nolint:gosec // dev-only test server, no timeouts needed
		log.Fatal(err)
	}
}
