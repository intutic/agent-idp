// Command harness-echo is the reference implementation of the Agent-IDP harness
// contract for kagent BYO agents (see pkg/kagent.BuildBYOAgent's doc). It exists as the
// simplest possible harness that proves the wiring end-to-end: model endpoint reachability,
// the AGENTIDP_* env contract, and the A2A protocol surface kagent's controller expects from
// a bring-your-own agent image.
//
// A2A protocol surface (verified empirically against a live kagent v0.9.12 install, kind,
// Aug 2026 — kagent has no published BYO-agent protocol doc, so this is the ground truth):
//
//   - GET /.well-known/agent-card.json — a static AgentCard document. Also used by kagent
//     as this pod's Kubernetes readiness probe, so it must always return 200 once the
//     process is up (it does not depend on the model endpoint being reachable).
//   - POST / — a JSON-RPC 2.0 request, method "message/send", params.message.parts[] with
//     kind "text" entries to concatenate as the prompt. Responds with
//     {"jsonrpc":"2.0","id":<echoed>,"result":{"kind":"message","messageId":<uuid>,
//     "parts":[{"kind":"text","text":<reply>}],"role":"agent"}}.
//
// On each message/send call, harness-echo makes exactly one OpenAI-compatible chat-
// completion request to AGENTIDP_MODEL_BASE_URL and returns the model's reply as the A2A
// result — proving the full agent -> model round trip, nothing more.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

// Env contract (see the implementation plan's harness env contract).
var (
	modelBaseURL  = os.Getenv("AGENTIDP_MODEL_BASE_URL")
	modelName     = os.Getenv("AGENTIDP_MODEL_NAME")
	systemMessage = os.Getenv("AGENTIDP_SYSTEM_MESSAGE")
)

const agentCardJSON = `{
  "name": "harness-echo",
  "description": "Agent-IDP reference BYO harness: relays one chat-completion call per message.",
  "version": "0.1.0",
  "capabilities": {},
  "defaultInputModes": ["text"],
  "defaultOutputModes": ["text"],
  "skills": []
}`

type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  struct {
		Message struct {
			Parts []struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"message"`
	} `json:"params"`
}

type a2aPart struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

type a2aMessageResult struct {
	Kind      string    `json:"kind"`
	MessageID string    `json:"messageId"`
	Role      string    `json:"role"`
	Parts     []a2aPart `json:"parts"`
}

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// chatMessage/chatCompletionRequest/chatCompletionResponse mirror the minimal OpenAI-
// compatible surface this harness calls (matches images/mockllm's server exactly, and is
// compatible with any real OpenAI-shaped /v1/chat/completions endpoint).
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

func handleAgentCard(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(agentCardJSON))
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func handleA2A(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req jsonrpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONRPCError(w, nil, -32700, fmt.Sprintf("parse error: %v", err))
		return
	}

	if req.Method != "message/send" {
		writeJSONRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		return
	}

	prompt := ""
	for _, p := range req.Params.Message.Parts {
		if p.Kind == "text" {
			prompt += p.Text
		}
	}

	reply, err := callModel(r.Context(), prompt)
	if err != nil {
		writeJSONRPCError(w, req.ID, -32000, fmt.Sprintf("model call failed: %v", err))
		return
	}

	writeJSONRPCResult(w, req.ID, a2aMessageResult{
		Kind:      "message",
		MessageID: newID(),
		Role:      "agent",
		Parts:     []a2aPart{{Kind: "text", Text: reply}},
	})
}

func callModel(ctx context.Context, prompt string) (string, error) {
	if modelBaseURL == "" {
		return "", fmt.Errorf("AGENTIDP_MODEL_BASE_URL is not set")
	}

	messages := []chatMessage{}
	if systemMessage != "" {
		messages = append(messages, chatMessage{Role: "system", Content: systemMessage})
	}
	messages = append(messages, chatMessage{Role: "user", Content: prompt})

	body, err := json.Marshal(chatCompletionRequest{Model: modelName, Messages: messages})
	if err != nil {
		return "", err
	}

	url := modelBaseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("model endpoint returned %d: %s", resp.StatusCode, string(respBody))
	}

	var cc chatCompletionResponse
	if err := json.Unmarshal(respBody, &cc); err != nil {
		return "", fmt.Errorf("decoding model response: %w", err)
	}
	if len(cc.Choices) == 0 {
		return "", fmt.Errorf("model response had no choices")
	}
	return cc.Choices[0].Message.Content, nil
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonrpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonrpcResponse{JSONRPC: "2.0", ID: id, Error: &jsonrpcError{Code: code, Message: message}})
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/agent-card.json", handleAgentCard)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/readyz", handleAgentCard) // readiness == "can we serve the AgentCard"
	mux.HandleFunc("/", handleA2A)

	log.Printf("harness-echo listening on :8080 (model base URL: %q)", modelBaseURL)
	if err := http.ListenAndServe(":8080", mux); err != nil { //nolint:gosec // dev/e2e reference harness, no timeouts needed
		log.Fatal(err)
	}
}
