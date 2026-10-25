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

// Package multica is a Multica runtime, written clean-room from
// docs/ecosystem/multica-runtime-protocol.md (and only from it, see docs/ecosystem/multica.md):
// it registers runtimes with a Multica server, claims their tasks, and runs each as a turn of a
// platform agent.
package multica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Client calls a Multica server's daemon API.
type Client struct {
	// BaseURL is the server, e.g. https://multica.example.com.
	BaseURL string
	// Token is the connector's personal access token.
	Token string
	HTTP  *http.Client
}

// StatusError is a call the server answered with a status other than 2xx.
type StatusError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// call sends body (nil for none) with bearer token, and decodes a JSON answer into out (nil to
// ignore it).
func (c *Client) call(ctx context.Context, method, path, token string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%s %s: reading the answer: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return &StatusError{Method: method, Path: path, Status: resp.StatusCode, Body: strings.TrimSpace(string(raw[:min(len(raw), 400)]))}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: decoding the answer: %w", method, path, err)
	}
	return nil
}

// RuntimeSpec is a runtime as the connector registers it.
type RuntimeSpec struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Version string `json:"version"`
	Status  string `json:"status"`
}

// RegisterRequest is POST /api/daemon/register's body.
type RegisterRequest struct {
	WorkspaceID     string        `json:"workspace_id"`
	DaemonID        string        `json:"daemon_id"`
	DeviceName      string        `json:"device_name"`
	CLIVersion      string        `json:"cli_version"`
	LaunchedBy      string        `json:"launched_by"`
	LegacyDaemonIDs []string      `json:"legacy_daemon_ids"`
	FailedProfiles  []string      `json:"failed_profiles"`
	Runtimes        []RuntimeSpec `json:"runtimes"`
}

// RegisteredRuntime is one runtime the server registered.
type RegisteredRuntime struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Register registers the runtimes and answers their ids, in the order sent.
func (c *Client) Register(ctx context.Context, r RegisterRequest) ([]RegisteredRuntime, error) {
	var out struct {
		Runtimes []RegisteredRuntime `json:"runtimes"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/daemon/register", c.Token, r, &out); err != nil {
		return nil, err
	}
	return out.Runtimes, nil
}

// Heartbeat reports runtime alive.
func (c *Client) Heartbeat(ctx context.Context, runtimeID string) error {
	return c.call(ctx, http.MethodPost, "/api/daemon/heartbeat", c.Token,
		map[string]any{"runtime_id": runtimeID, "supports_batch_import": false}, nil)
}

// Agent is a claimed task's agent.
type Agent struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	// CustomEnv, CustomArgs and MCPConfig are what the agent's owner configured; Skills its
	// skills, inline (the claim carries them to a client that announces no skill bundles).
	CustomEnv  map[string]string `json:"custom_env"`
	CustomArgs []string          `json:"custom_args"`
	MCPConfig  *MCPConfig        `json:"mcp_config"`
	Skills     []Skill           `json:"skills"`
}

// MCPConfig is an agent's MCP servers.
type MCPConfig struct {
	Servers map[string]MCPServer `json:"mcpServers"`
}

// MCPServer is one of them; the connector hands on only remote (http) ones.
type MCPServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

// Skill is one of an agent's skills: its SKILL.md and its supporting files.
type Skill struct {
	Name    string      `json:"name"`
	Content string      `json:"content"`
	Files   []SkillFile `json:"files"`
}

// SkillFile is a skill's supporting file, by its path under the skill.
type SkillFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Repo is one of the workspace's repositories.
type Repo struct {
	URL         string `json:"url"`
	Description string `json:"description"`
}

// Task is a claimed task (the fields the connector reads).
type Task struct {
	ID              string `json:"id"`
	RuntimeID       string `json:"runtime_id"`
	WorkspaceID     string `json:"workspace_id"`
	IssueID         string `json:"issue_id"`
	IssueIdentifier string `json:"issue_identifier"`
	ThreadName      string `json:"thread_name"`
	Agent           Agent  `json:"agent"`
	AuthToken       string `json:"auth_token"`
	Attempt         int    `json:"attempt"`
	MaxAttempts     int    `json:"max_attempts"`
	// DispatchedAt is the claim's own time, which start must echo verbatim.
	DispatchedAt string `json:"dispatched_at"`
	// Kind is "direct" (an assignment) or "comment", whose Trigger* fields are the comment the
	// task answers.
	Kind                  string `json:"kind"`
	TriggerCommentContent string `json:"trigger_comment_content"`
	TriggerAuthorName     string `json:"trigger_author_name"`
	// Repos are the workspace's repositories.
	Repos []Repo `json:"repos"`
}

// Claim claims up to maxTasks tasks of the runtimes.
func (c *Client) Claim(ctx context.Context, daemonID string, maxTasks int, runtimeIDs []string) ([]Task, error) {
	var out struct {
		Tasks []Task `json:"tasks"`
	}
	err := c.call(ctx, http.MethodPost, "/api/daemon/tasks/claim", c.Token,
		map[string]any{"daemon_id": daemonID, "max_tasks": maxTasks, "runtime_ids": runtimeIDs}, &out)
	return out.Tasks, err
}

func taskPath(id, call string) string {
	return "/api/daemon/tasks/" + url.PathEscape(id) + "/" + call
}

// Start reports the task started on its runtime. dispatched_at is the claim's own, echoed: the
// server refuses any other as a stale claim (409).
func (c *Client) Start(ctx context.Context, t *Task) error {
	return c.call(ctx, http.MethodPost, taskPath(t.ID, "start"), c.Token, map[string]any{
		"runtime_id": t.RuntimeID, "dispatched_at": t.DispatchedAt, "capabilities": []string{},
	}, nil)
}

// Progress reports the task's step-th step.
func (c *Client) Progress(ctx context.Context, taskID string, step int, summary string) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "progress"), c.Token,
		map[string]any{"step": step, "summary": summary}, nil)
}

// Message is one of a task's messages.
type Message struct {
	Seq       int    `json:"seq"`
	Type      string `json:"type"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

// Messages reports the task's messages.
func (c *Client) Messages(ctx context.Context, taskID string, msgs []Message) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "messages"), c.Token, map[string]any{"messages": msgs}, nil)
}

// Session reports the session the task runs in.
func (c *Client) Session(ctx context.Context, taskID, sessionID, workDir string) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "session"), c.Token,
		map[string]any{"session_id": sessionID, "work_dir": workDir}, nil)
}

// Status answers the task's status at the server ("running", "cancelled", ...).
func (c *Client) Status(ctx context.Context, taskID string) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	err := c.call(ctx, http.MethodGet, taskPath(taskID, "status"), c.Token, nil, &out)
	return out.Status, err
}

// Usage is one usage row.
type Usage struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
}

// ReportUsage reports the task's usage.
func (c *Client) ReportUsage(ctx context.Context, taskID string, rows []Usage) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "usage"), c.Token, map[string]any{"usage": rows}, nil)
}

// Complete reports the task done, with the agent's answer.
func (c *Client) Complete(ctx context.Context, t *Task, output string) error {
	return c.call(ctx, http.MethodPost, taskPath(t.ID, "complete"), c.Token,
		map[string]any{"output": output, "workspace_id": t.WorkspaceID}, nil)
}

// FailureAgentError is the failure_reason the record shows for an agent that failed.
const FailureAgentError = "agent_error.process_failure"

// Fail reports the task failed.
func (c *Client) Fail(ctx context.Context, taskID, msg, sessionID, workDir string) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "fail"), c.Token, map[string]any{
		"error": msg, "failure_reason": FailureAgentError, "session_id": sessionID, "work_dir": workDir,
	}, nil)
}

// CancelAck acknowledges the task's cancel.
func (c *Client) CancelAck(ctx context.Context, taskID string) error {
	return c.call(ctx, http.MethodPost, taskPath(taskID, "cancel-ack"), c.Token, nil, nil)
}

// Issue is the issue a task works on (the fields the connector reads).
type Issue struct {
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// ReadIssue reads the task's issue, with the task's own token.
func (c *Client) ReadIssue(ctx context.Context, t *Task) (*Issue, error) {
	var out Issue
	if err := c.call(ctx, http.MethodGet, "/api/issues/"+url.PathEscape(t.IssueID), t.AuthToken, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
