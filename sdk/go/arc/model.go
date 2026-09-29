package arc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ChatMessage is one OpenAI-compatible chat message.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is a function call the model asked for.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// MaxToolRounds bounds how many times Chat hands the model tool results before giving up.
const MaxToolRounds = 8

var modelHTTP = &http.Client{Timeout: 120 * time.Second}

// Chat asks the model to answer messages, carrying sessionID in the session header so the
// platform attributes the usage to the session. When tools is non-empty, the model may call
// them: each round offers them as functions, runs the calls the model makes and hands it the
// results, until it answers in text.
func (rt *Runtime) Chat(ctx context.Context, messages []ChatMessage, sessionID string, tools []BoundTool) (string, error) {
	byName := make(map[string]BoundTool, len(tools))
	offered := make([]any, 0, len(tools))
	for _, t := range tools {
		byName[t.Name] = t
		offered = append(offered, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": t.Parameters,
		}})
	}
	messages = append([]ChatMessage(nil), messages...)
	for range MaxToolRounds {
		body := map[string]any{"model": rt.ModelName, "messages": messages}
		if len(offered) > 0 {
			body["tools"] = offered
		}
		msg, err := rt.chatCompletion(ctx, body, sessionID)
		if err != nil {
			return "", err
		}
		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}
		messages = append(messages, ChatMessage{Role: "assistant", Content: msg.Content, ToolCalls: msg.ToolCalls})
		for _, call := range msg.ToolCalls {
			messages = append(messages, ChatMessage{Role: "tool", ToolCallID: call.ID, Content: runTool(ctx, byName, call)})
		}
	}
	return "", fmt.Errorf("the model was still calling tools after %d rounds", MaxToolRounds)
}

// runTool runs one call; a failure is the model's to see, as the call's result.
func runTool(ctx context.Context, byName map[string]BoundTool, call ToolCall) string {
	tool, ok := byName[call.Function.Name]
	if !ok {
		return fmt.Sprintf("error: no tool named %q", call.Function.Name)
	}
	args := map[string]any{}
	if call.Function.Arguments != "" {
		if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
			return "error: arguments are not a JSON object: " + err.Error()
		}
	}
	result, err := tool.Call(ctx, args)
	if err != nil {
		return "error: " + err.Error()
	}
	return result
}

func (rt *Runtime) chatCompletion(ctx context.Context, body map[string]any, sessionID string) (*ChatMessage, error) {
	if rt.ModelBaseURL == "" {
		return nil, errors.New("AGENTIDP_MODEL_BASE_URL is not set")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.ModelBaseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rt.APIKey())
	if sessionID != "" {
		req.Header.Set(SessionHeader, sessionID)
	}
	resp, err := modelHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("model endpoint unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model endpoint returned %d: %.300s", resp.StatusCode, payload)
	}
	var cc struct {
		Choices []struct {
			Message struct {
				Content   *string    `json:"content"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &cc); err != nil {
		return nil, fmt.Errorf("decoding model response: %w", err)
	}
	if len(cc.Choices) == 0 {
		return nil, errors.New("model response had no choices")
	}
	m := cc.Choices[0].Message
	out := &ChatMessage{Role: "assistant", ToolCalls: m.ToolCalls}
	if m.Content != nil {
		out.Content = *m.Content
	}
	return out, nil
}
