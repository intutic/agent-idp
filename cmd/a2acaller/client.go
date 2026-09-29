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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// a2aClient issues A2A JSON-RPC 2.0 calls against one target endpoint (a ManagedAgent's own
// gateway-fronted URL).
type a2aClient struct {
	baseURL    string
	httpClient *http.Client
	// tokenFile, when set, holds the bearer the gateway requires of callers (P7): the pod's
	// projected service-account token for the gateway's audience, read on every call because
	// the kubelet rotates it.
	tokenFile string
	// pollInterval is overridden by tests to avoid real sleeps; production leaves it at
	// its zero value (defaultPollInterval).
	pollInterval time.Duration
}

// jsonrpcRequest/jsonrpcResponse/jsonrpcError mirror the exact shapes
// images/harness-echo/main.go's own server side already established as this codebase's
// A2A JSON-RPC convention — duplicated here (not shared: harness-echo is a separate Go
// module with no dependency on this one, and this binary has no reason to depend on an
// images/ module either) rather than invented fresh.
type jsonrpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// messageSendParams is message/send's params.message shape — contextId/messageId are both
// set to the SAME deterministic value (see this package's own doc on cmd/a2acaller's
// idempotency contract).
type messageSendParams struct {
	Message a2aMessage `json:"message"`
}

type a2aMessage struct {
	Role      string    `json:"role"`
	ContextID string    `json:"contextId,omitempty"`
	MessageID string    `json:"messageId"`
	Parts     []a2aPart `json:"parts"`
}

type a2aPart struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// a2aResult is the union of A2A's two possible message/send (and tasks/get) result shapes:
// a direct "message" reply (e.g. images/harness-echo's own response — see that file's own
// doc, no task lifecycle at all), or a "task" whose own status.state may or may not be
// terminal yet (e.g. kagent's ADK — see test/e2e/m15_agentgateway_test.go's own live-
// observed response shape, status.state="completed" with artifacts/history). Both shapes
// are parsed permissively (unknown/absent fields simply stay zero-valued) since this
// binary's only real dependency on the payload is "is there text, and is a task done".
type a2aResult struct {
	Kind      string        `json:"kind"`
	ID        string        `json:"id"`
	MessageID string        `json:"messageId"`
	Role      string        `json:"role"`
	Parts     []a2aPart     `json:"parts"`
	Status    *a2aStatus    `json:"status,omitempty"`
	Artifacts []a2aArtifact `json:"artifacts,omitempty"`
}

// a2aArtifact mirrors an Artifact's own nested parts[] shape (an artifact wraps a parts list,
// unlike a bare message's own flat parts[] — see the live-observed shape referenced above).
type a2aArtifact struct {
	Parts []a2aPart `json:"parts"`
}

type a2aStatus struct {
	State string `json:"state"`
}

// terminalTaskStates are A2A's own terminal task.status.state values (verified against the
// same live response shape referenced on a2aResult's own doc) — anything else
// (submitted/working/input-required/auth-required, or an as-yet-unrecognized future value)
// is treated as "still going", never as an error, matching this binary's own poll-until-
// terminal contract.
var terminalTaskStates = map[string]bool{
	"completed": true,
	"failed":    true,
	"canceled":  true,
	"rejected":  true,
}

func (c *a2aClient) interval() time.Duration {
	if c.pollInterval > 0 {
		return c.pollInterval
	}
	return defaultPollInterval
}

// run sends one message/send call and, if the result is an unresolved task, polls
// tasks/get until it reaches a terminal state or ctx is done. Returns the final text.
func (c *a2aClient) run(ctx context.Context, contextID, input string) (string, error) {
	result, err := c.call(ctx, "message/send", messageSendParams{
		Message: a2aMessage{
			Role:      "user",
			ContextID: contextID,
			MessageID: contextID,
			Parts:     []a2aPart{{Kind: "text", Text: input}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("message/send: %w", err)
	}

	if result.Kind != "task" {
		// A direct message reply (or an unrecognized kind, treated the same way — best
		// effort to extract whatever text is there rather than erroring on an
		// unanticipated-but-harmless kind value).
		return joinText(result.Parts), nil
	}
	if terminalTaskStates[result.Status.stateOrEmpty()] {
		return extractTaskText(result), nil
	}

	taskID := result.ID
	ticker := time.NewTicker(c.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("task %q did not reach a terminal state before the deadline: %w", taskID, ctx.Err())
		case <-ticker.C:
			result, err := c.call(ctx, "tasks/get", map[string]string{"id": taskID})
			if err != nil {
				// A transient poll error must not abandon the loop early — the task may
				// still resolve; only ctx's own deadline ends this loop.
				continue
			}
			if terminalTaskStates[result.Status.stateOrEmpty()] {
				return extractTaskText(result), nil
			}
		}
	}
}

func (s *a2aStatus) stateOrEmpty() string {
	if s == nil {
		return ""
	}
	return s.State
}

// extractTaskText prefers the LAST artifact's text (an agent's own final answer, per the
// live-observed A2A response shape — see a2aResult's own doc) and falls back to the bare
// result.Parts (some backends may reply on a terminal task directly, without a separate
// artifacts list) if there are none.
func extractTaskText(result *a2aResult) string {
	if len(result.Artifacts) > 0 {
		return joinText(result.Artifacts[len(result.Artifacts)-1].Parts)
	}
	return joinText(result.Parts)
}

func joinText(parts []a2aPart) string {
	var out strings.Builder
	for _, p := range parts {
		if p.Kind == "text" || p.Kind == "" {
			out.WriteString(p.Text)
		}
	}
	return out.String()
}

// call issues one JSON-RPC 2.0 request against c.baseURL and returns its parsed result.
func (c *a2aClient) call(ctx context.Context, method string, params any) (*a2aResult, error) {
	body, err := json.Marshal(jsonrpcRequest{JSONRPC: "2.0", ID: "1", Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("encoding request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.tokenFile != "" {
		token, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return nil, fmt.Errorf("reading the gateway token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading %s response: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d: %s", method, resp.StatusCode, string(respBody))
	}

	var rpcResp jsonrpcResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("decoding %s response: %w (body: %s)", method, err, string(respBody))
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("%s returned a JSON-RPC error (code %d): %s", method, rpcResp.Error.Code, rpcResp.Error.Message)
	}

	var result a2aResult
	if err := json.Unmarshal(rpcResp.Result, &result); err != nil {
		return nil, fmt.Errorf("decoding %s result: %w (result: %s)", method, err, string(rpcResp.Result))
	}
	return &result, nil
}
