// Command harness-echo is the reference implementation of the Agent-IDP harness
// contract for kagent BYO agents (see pkg/kagent.BuildBYOAgent's doc). It exists as the
// simplest possible harness that proves the wiring end-to-end: model endpoint reachability,
// the AGENTIDP_* env contract, and the A2A protocol surface kagent's controller expects from
// a bring-your-own agent image.
//
// A2A protocol surface — see the canonical contract doc, pkg/harness/contract.go, for the
// full ground truth (verified empirically against a live kagent v0.9.12 install) and the
// M15/D14 unification history:
//
//   - GET /.well-known/agent-card.json — an AgentCard document. Also used by kagent as this
//     pod's Kubernetes readiness probe, so it must always return 200 once the process is up
//     (it does not depend on the model endpoint being reachable). When AGENTIDP_A2A_URL is
//     set (harness.A2AURLEnvVar — M15's gateway wiring), the card's "url" field is that
//     value, required for agentgateway's native A2A backend to rewrite it correctly; when
//     unset, "url" is omitted (matches this harness's pre-M15 static-card behavior).
//   - POST / — a JSON-RPC 2.0 request, method "message/send", params.message.parts[] with
//     kind "text" entries to concatenate as the prompt. Responds with
//     {"jsonrpc":"2.0","id":<echoed>,"result":{"kind":"message","messageId":<uuid>,
//     "parts":[{"kind":"text","text":<reply>}],"role":"agent"}}.
//
// On each message/send call, harness-echo makes exactly one OpenAI-compatible chat-
// completion request to AGENTIDP_MODEL_BASE_URL and returns the model's reply as the A2A
// result — proving the full agent -> model round trip, nothing more.
//
// M16/D17: forwards the inbound request's sessionHeader (if set — see
// pkg/harness/contract.go's SessionHeader doc for why this exists and its full contract)
// onto the outbound model call unchanged, so guardian can attribute usage to the right
// AgentSession. Hardcoded rather than importing pkg/harness for the same self-contained-
// module reason the env var names above are hardcoded.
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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Env contract (see the implementation plan's harness env contract). a2aURL mirrors
// pkg/harness.A2AURLEnvVar's name — hardcoded rather than imported since this image is a
// self-contained Go module with no dependency on the main module (same convention
// cmd/nemo-shim's detectRequest/detectResponse types already document for a shared wire
// shape maintained independently on each side).
var (
	modelBaseURL  = os.Getenv("AGENTIDP_MODEL_BASE_URL")
	modelName     = os.Getenv("AGENTIDP_MODEL_NAME")
	systemMessage = os.Getenv("AGENTIDP_SYSTEM_MESSAGE")
	a2aURL        = os.Getenv("AGENTIDP_A2A_URL")
)

// sessionHeader mirrors pkg/harness.SessionHeader's value — see that constant's doc for the
// full M16/D17 propagation contract this harness implements below.
const sessionHeader = "x-agentidp-session"

// agentCard is the AgentCard type this harness serves — a subset of the real A2A AgentCard
// schema, just the fields this harness's own doc comment promises. URL is only populated
// when a2aURL is set (see this file's doc and pkg/harness/contract.go).
type agentCard struct {
	Name               string          `json:"name"`
	Description        string          `json:"description"`
	Version            string          `json:"version"`
	ProtocolVersion    string          `json:"protocolVersion"`
	Capabilities       a2aCapabilities `json:"capabilities"`
	DefaultInputModes  []string        `json:"defaultInputModes"`
	DefaultOutputModes []string        `json:"defaultOutputModes"`
	Skills             []any           `json:"skills"`
	URL                string          `json:"url,omitempty"`
}

func buildAgentCard() agentCard {
	return agentCard{
		Name:               "harness-echo",
		Description:        "Agent-IDP reference BYO harness: relays one chat-completion call per message.",
		Version:            "0.1.0",
		ProtocolVersion:    "0.3.0", // ARC-4: the A2A version this harness speaks
		DefaultInputModes:  []string{"text"},
		DefaultOutputModes: []string{"text"},
		Skills:             toolSkills,
		URL:                a2aURL,
		Capabilities:       a2aCapabilities{Streaming: true}, // ARC-9: message/stream is served
	}
}

// toolSkills is what the card advertises for the tools the platform bound (Agent Runtime
// Contract §4: TOOL_<NAME>_URL, TOOL_<NAME>_TOKEN, TOOL_<NAME>_PROTOCOL). An MCP or Service tool
// is one skill; a UTCP provider (PROTOCOL=utcp, URL = its manual) is read at start and every
// tool the manual declares is a skill of its own — the manual, not the platform, says what the
// provider can do.
var toolSkills = discoverToolSkills()

var toolEnvPattern = regexp.MustCompile(`^TOOL_([A-Z0-9_]+)_(URL|TOKEN|PROTOCOL)$`)

type boundTool struct{ url, token, protocol string }

func discoverToolSkills() []any {
	tools := map[string]*boundTool{}
	for _, kv := range os.Environ() {
		key, value, _ := strings.Cut(kv, "=")
		m := toolEnvPattern.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		t := tools[m[1]]
		if t == nil {
			t = &boundTool{}
			tools[m[1]] = t
		}
		switch m[2] {
		case "URL":
			t.url = value
		case "TOKEN":
			t.token = value
		case "PROTOCOL":
			t.protocol = value
		}
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	skills := []any{}
	for _, name := range names {
		t := tools[name]
		id := strings.ToLower(name)
		if t.protocol != "utcp" {
			skills = append(skills, map[string]any{"id": "tool-" + id, "name": id, "description": "Bound tool " + id + " at " + t.url, "tags": []string{"tool"}})
			continue
		}
		manual, err := fetchUTCPManual(t.url, t.token)
		if err != nil {
			log.Printf("harness-echo: UTCP manual for tool %s at %s: %v", id, t.url, err)
			skills = append(skills, map[string]any{"id": "tool-" + id, "name": id, "description": "UTCP provider " + id + " (manual unavailable at start)", "tags": []string{"tool", "utcp"}})
			continue
		}
		for _, tool := range manual.Tools {
			skills = append(skills, map[string]any{
				"id": "tool-" + id + "-" + tool.Name, "name": tool.Name, "description": tool.Description,
				"tags": append([]string{"tool", "utcp", id}, tool.Tags...),
			})
		}
	}
	return skills
}

// utcpManual is the part of a UTCP manual the card needs.
type utcpManual struct {
	Tools []struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Tags        []string `json:"tags"`
	} `json:"tools"`
}

func fetchUTCPManual(url, token string) (*utcpManual, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("manual answered %s", resp.Status)
	}
	var m utcpManual
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  struct {
		Message struct {
			ContextID string `json:"contextId"`
			Parts     []struct {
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

type a2aCapabilities struct {
	Streaming bool `json:"streaming"`
}

type a2aMessageResult struct {
	Kind      string    `json:"kind"`
	MessageID string    `json:"messageId"`
	Role      string    `json:"role"`
	ContextID string    `json:"contextId,omitempty"`
	Parts     []a2aPart `json:"parts"`
	// Metadata is A2A's free-form message metadata. This harness records which pod served
	// the turn ("servedBy": the hostname), which is how the M5b per-session sandbox gate
	// proves two sessions landed on two different pods without touching pod labels.
	Metadata map[string]string `json:"metadata,omitempty"`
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
	_ = json.NewEncoder(w).Encode(buildAgentCard())
}

// bootID and handled are in-process state and nothing else, reported in every reply's
// metadata: a snapshot-restored process keeps both, a fresh one starts with a new ID and zero
// — the in-band proof of a memory-preserving pause (M5d), since GKE reports nothing when it
// cold-starts instead of restoring.
var (
	bootID  = newID()
	handled atomic.Int64
)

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

	if req.Method != "message/send" && req.Method != "message/stream" {
		writeJSONRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		return
	}

	prompt := ""
	for _, p := range req.Params.Message.Parts {
		if p.Kind == "text" {
			prompt += p.Text
		}
	}

	reply, err := callModel(r.Context(), prompt, r.Header.Get(sessionHeader))
	if err != nil {
		writeJSONRPCError(w, req.ID, -32000, fmt.Sprintf("model call failed: %v", err))
		return
	}

	result := a2aMessageResult{
		Kind:      "message",
		MessageID: newID(),
		Role:      "agent",
		ContextID: req.Params.Message.ContextID, // ARC §3: return the contextId we were given
		Parts:     []a2aPart{{Kind: "text", Text: reply}},
		Metadata:  map[string]string{"servedBy": hostname(), "bootID": bootID, "handled": strconv.FormatInt(handled.Add(1), 10)},
	}
	if req.Method == "message/stream" {
		writeSSEStream(w, req.ID, req.Params.Message.ContextID, result)
		return
	}
	writeJSONRPCResult(w, req.ID, result)
}

// writeSSEStream answers message/stream (A2A v0.3 SSE, ARC-9): a Task in state submitted, one
// artifact-update carrying the reply, and a final status-update completed — each a JSON-RPC 2.0
// response echoing the request id, as server-sent events. Three events is the smallest honest
// stream; the model call itself is not streamed.
func writeSSEStream(w http.ResponseWriter, id json.RawMessage, contextID string, reply a2aMessageResult) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	taskID := newID()
	events := []any{
		map[string]any{"kind": "task", "id": taskID, "contextId": contextID, "status": map[string]any{"state": "submitted"}},
		map[string]any{"kind": "artifact-update", "taskId": taskID, "contextId": contextID, "lastChunk": true,
			"artifact": map[string]any{"artifactId": newID(), "parts": reply.Parts}},
		map[string]any{"kind": "status-update", "taskId": taskID, "contextId": contextID, "final": true,
			"status": map[string]any{"state": "completed", "message": reply}},
	}
	for _, ev := range events {
		frame, _ := json.Marshal(jsonrpcResponse{JSONRPC: "2.0", ID: id, Result: ev})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func callModel(ctx context.Context, prompt, sessionID string) (string, error) {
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
	if sessionID != "" {
		req.Header.Set(sessionHeader, sessionID)
	}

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
	if names := os.Getenv("ECHO_DEBUG_ENV"); names != "" {
		mux.HandleFunc("/debug/env", debugEnv(strings.Split(names, ",")))
	}

	log.Printf("harness-echo listening on :8080 (model base URL: %q)", modelBaseURL)
	if err := http.ListenAndServe(":8080", mux); err != nil { //nolint:gosec // dev/e2e reference harness, no timeouts needed
		log.Fatal(err)
	}
}

// debugEnv serves the process's arguments and the named environment variables, so a test can
// see what spec.harness.command, args and env delivered to the running harness. Only names the
// deployment lists in ECHO_DEBUG_ENV are shown, never the whole environment, which holds tool
// credentials; the endpoint does not exist without that variable.
func debugEnv(names []string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		env := map[string]string{}
		for _, n := range names {
			if v, ok := os.LookupEnv(strings.TrimSpace(n)); ok {
				env[strings.TrimSpace(n)] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"args": os.Args, "env": env})
	}
}

// hostname is the pod name under Kubernetes (the kernel hostname); "unknown" when unreadable.
func hostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}
