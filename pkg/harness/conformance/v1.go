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

package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// The A2A v1.0 checks (ARC-12, ARC-12b, ARC-13). v1.0's JSON-RPC binding is the protobuf JSON
// form of its messages: a result is {"message": ...} or {"task": ...}, a role is ROLE_AGENT, a
// part is {"text": ...} with no kind, and a stream's events are {"message"|"task"|"statusUpdate"|
// "artifactUpdate": ...}, the last a message or a status update in a state that ends the turn.

func v1Request(id, method, prompt string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method,
		"params": map[string]any{"message": map[string]any{
			"role": "ROLE_USER", "messageId": id,
			"parts": []any{map[string]any{"text": prompt}},
		}},
	}
}

// checkV1Send requires a v1.0 SendMessage result: the request id echoed, and a message from
// the agent or a task carrying agent text.
func checkV1Send(reply map[string]any, err error, id string) error {
	if err := checkResult(reply, err, id); err != nil {
		return err
	}
	result := reply["result"].(map[string]any)
	if msg, ok := result["message"].(map[string]any); ok {
		if msg["role"] != "ROLE_AGENT" || !v1HasText(msg) {
			return fmt.Errorf("message result has no ROLE_AGENT text part: %.200v", msg)
		}
		return nil
	}
	if task, ok := result["task"].(map[string]any); ok {
		if v1TaskHasText(task) {
			return nil
		}
		return errors.New("task result carries no agent text")
	}
	return fmt.Errorf("result is neither {\"message\"} nor {\"task\"}: %.200v", result)
}

// checkV1Stream sends SendStreamingMessage and requires server-sent events, each a JSON-RPC
// response echoing the id with one v1.0 event, agent text among them, and the last a message or
// a status update whose state ends the turn.
func checkV1Stream(ctx context.Context, c *http.Client, endpoint, prompt string) error {
	events, err := streamResults(ctx, c, endpoint, v1Request("arc-probe-12b", "SendStreamingMessage", prompt), "arc-probe-12b")
	if err != nil {
		return err
	}
	text := false
	for _, ev := range events {
		switch {
		case ev["message"] != nil:
			text = text || v1HasText(ev["message"].(map[string]any))
		case ev["task"] != nil:
			text = text || v1TaskHasText(ev["task"].(map[string]any))
		case ev["artifactUpdate"] != nil:
			art, _ := ev["artifactUpdate"].(map[string]any)["artifact"].(map[string]any)
			text = text || v1HasText(art)
		case ev["statusUpdate"] != nil:
			st, _ := ev["statusUpdate"].(map[string]any)["status"].(map[string]any)
			msg, _ := st["message"].(map[string]any)
			text = text || v1HasText(msg)
		default:
			return fmt.Errorf("event is not a v1.0 message, task, statusUpdate or artifactUpdate: %.200v", ev)
		}
	}
	// The stream ends with a message, or with a status update or task in a state that ends the
	// turn (kagent 1.0 ends one with the terminal Task itself).
	last := events[len(events)-1]
	if last["message"] == nil {
		holder, _ := last["statusUpdate"].(map[string]any)
		if holder == nil {
			holder, _ = last["task"].(map[string]any)
		}
		st, _ := holder["status"].(map[string]any)
		if state, _ := st["state"].(string); !slices.Contains(turnEndingStates, state) {
			return fmt.Errorf("last event must be a message, or a statusUpdate or task in a state that ends the turn, got %.200v", last)
		}
	}
	if !text {
		return errors.New("no event carried agent text")
	}
	return nil
}

// turnEndingStates are the v1.0 task states after which a stream ends: terminal, or waiting on
// the client.
var turnEndingStates = []string{
	"TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED",
	"TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED",
}

func v1HasText(m map[string]any) bool {
	parts, _ := m["parts"].([]any)
	return slices.ContainsFunc(parts, func(p any) bool {
		pm, _ := p.(map[string]any)
		t, _ := pm["text"].(string)
		return strings.TrimSpace(t) != ""
	})
}

func v1TaskHasText(task map[string]any) bool {
	arts, _ := task["artifacts"].([]any)
	if slices.ContainsFunc(arts, func(a any) bool { am, _ := a.(map[string]any); return am != nil && v1HasText(am) }) {
		return true
	}
	history, _ := task["history"].([]any)
	if slices.ContainsFunc(history, func(h any) bool {
		hm, _ := h.(map[string]any)
		return hm != nil && hm["role"] == "ROLE_AGENT" && v1HasText(hm)
	}) {
		return true
	}
	st, _ := task["status"].(map[string]any)
	msg, _ := st["message"].(map[string]any)
	return msg != nil && v1HasText(msg)
}

// cardStreams reports whether the card advertises streaming, which makes ARC-9 and ARC-12b
// requirements rather than recommendations.
func cardStreams(card map[string]any) bool {
	caps, _ := card["capabilities"].(map[string]any)
	s, _ := caps["streaming"].(bool)
	return s
}

// cardGRPCAddress returns the address of the card's A2A v1.0 gRPC interface, "" when it lists
// none.
func cardGRPCAddress(card map[string]any) string {
	interfaces, _ := card["supportedInterfaces"].([]any)
	for _, i := range interfaces {
		m, _ := i.(map[string]any)
		if m["protocolBinding"] == "GRPC" {
			addr, _ := m["url"].(string)
			if u, err := url.Parse(addr); err == nil && u.Host != "" {
				return u.Host // a URL form (grpc://host:port); the bare form is host:port already
			}
			return addr
		}
	}
	return ""
}

// checkGRPC sends a SendMessage over the A2A v1.0 gRPC binding at addr, plaintext.
func checkGRPC(ctx context.Context, addr, prompt string) error {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := a2apb.NewA2AServiceClient(conn).SendMessage(ctx, &a2apb.SendMessageRequest{Message: &a2apb.Message{
		MessageId: "arc-probe-13", Role: a2apb.Role_ROLE_USER,
		Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: prompt}}},
	}})
	if err != nil {
		return fmt.Errorf("gRPC SendMessage to %s: %w", addr, err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if msg := resp.GetMessage(); msg != nil {
		for _, p := range msg.GetParts() {
			if strings.TrimSpace(p.GetText()) != "" {
				return nil
			}
		}
	}
	if task := resp.GetTask(); task != nil {
		for _, a := range task.GetArtifacts() {
			for _, p := range a.GetParts() {
				if strings.TrimSpace(p.GetText()) != "" {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("gRPC reply carries no agent text: %.200s", raw)
}

// streamResults posts body asking for server-sent events and returns each event's JSON-RPC
// result, requiring every event to echo id and none to carry an error.
func streamResults(ctx context.Context, c *http.Client, endpoint string, body map[string]any, id string) ([]map[string]any, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return readSSEResults(resp, id)
}
