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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// The task checks (ARC-14..17, contract v0.3 §5): a turn sent without waiting is a task the
// harness answers for until it ends; cancelling one ends it; a turn may run longer than any
// fixed cap; resubscribing to a task replays it. They run in A2A 0.3 when the harness speaks it,
// and in 1.0 otherwise.

// taskProbe sends and follows tasks in one A2A version.
type taskProbe struct {
	c        *http.Client
	endpoint string
	v1       bool
}

// send sends prompt without waiting and returns the task id the harness answered with.
func (p taskProbe) send(ctx context.Context, id, prompt string) (string, error) {
	var body map[string]any
	if p.v1 {
		body = v1Request(id, "SendMessage", prompt)
		body["params"].(map[string]any)["configuration"] = map[string]any{"returnImmediately": true}
	} else {
		body = map[string]any{"jsonrpc": "2.0", "id": id, "method": "message/send", "params": map[string]any{
			"configuration": map[string]any{"blocking": false},
			"message": map[string]any{"role": "user", "messageId": id,
				"parts": []any{map[string]any{"kind": "text", "text": prompt}}},
		}}
	}
	reply, err := postJSON(ctx, p.c, p.endpoint, body)
	if err := checkResult(reply, err, id); err != nil {
		return "", err
	}
	result, _ := reply["result"].(map[string]any)
	task := result
	if p.v1 {
		task, _ = result["task"].(map[string]any)
	}
	taskID, _ := task["id"].(string)
	if taskID == "" || (!p.v1 && task["kind"] != "task") {
		return "", fmt.Errorf("a send that asks not to wait answered %.200v, not a task", result)
	}
	return taskID, nil
}

// get answers the task's state ("completed", "working", ...: the 0.3 spelling in either
// version) and the task itself.
func (p taskProbe) get(ctx context.Context, taskID string) (string, map[string]any, error) {
	method := "tasks/get"
	if p.v1 {
		method = "GetTask"
	}
	reply, err := postJSON(ctx, p.c, p.endpoint, map[string]any{"jsonrpc": "2.0", "id": "arc-get", "method": method,
		"params": map[string]any{"id": taskID}})
	if err := checkResult(reply, err, "arc-get"); err != nil {
		return "", nil, fmt.Errorf("%s %s: %w", method, taskID, err)
	}
	task, _ := reply["result"].(map[string]any)
	return taskState(task), task, nil
}

// cancel cancels the task and answers the state the harness reports right after.
func (p taskProbe) cancel(ctx context.Context, taskID string) (string, error) {
	method := "tasks/cancel"
	if p.v1 {
		method = "CancelTask"
	}
	reply, err := postJSON(ctx, p.c, p.endpoint, map[string]any{"jsonrpc": "2.0", "id": "arc-cancel", "method": method,
		"params": map[string]any{"id": taskID}})
	if err := checkResult(reply, err, "arc-cancel"); err != nil {
		return "", fmt.Errorf("%s %s: %w", method, taskID, err)
	}
	task, _ := reply["result"].(map[string]any)
	return taskState(task), nil
}

// await polls the task until it ends or within passes.
func (p taskProbe) await(ctx context.Context, taskID string, within time.Duration) (string, map[string]any, error) {
	deadline := time.Now().Add(within)
	for {
		state, task, err := p.get(ctx, taskID)
		if err != nil {
			return "", nil, err
		}
		if terminalState(state) {
			return state, task, nil
		}
		if time.Now().After(deadline) {
			return state, task, fmt.Errorf("task %s still %s after %s", taskID, state, within)
		}
		select {
		case <-ctx.Done():
			return state, task, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func taskState(task map[string]any) string {
	st, _ := task["status"].(map[string]any)
	s, _ := st["state"].(string)
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(s, "TASK_STATE_")), "_", "-")
}

func terminalState(state string) bool {
	switch state {
	case "completed", "canceled", "failed", "rejected":
		return true
	}
	return false
}

func taskHasText(task map[string]any, v1 bool) bool {
	if v1 {
		return v1TaskHasText(task)
	}
	for _, a := range anySlice(task["artifacts"]) {
		if am, _ := a.(map[string]any); am != nil && hasText(am["parts"]) {
			return true
		}
	}
	st, _ := task["status"].(map[string]any)
	msg, _ := st["message"].(map[string]any)
	return msg != nil && hasText(msg["parts"])
}

func anySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// checkAsyncTask is ARC-14: a send that asks not to wait answers a task, which the harness then
// reports finished, with the agent's output.
func checkAsyncTask(ctx context.Context, p taskProbe, prompt string) (string, error) {
	taskID, err := p.send(ctx, "arc-probe-14", prompt)
	if err != nil {
		return "", err
	}
	state, task, err := p.await(ctx, taskID, 2*time.Minute)
	if err != nil {
		return taskID, err
	}
	if state != "completed" {
		return taskID, fmt.Errorf("task %s ended %s, want completed", taskID, state)
	}
	if !taskHasText(task, p.v1) {
		return taskID, fmt.Errorf("completed task %s carries no agent text: %.300v", taskID, task)
	}
	return taskID, nil
}

// checkSecondTurn is ARC-14b, right after ARC-14: a second turn in the same conversation (every
// probe send carries no contextId) completes with the agent's text, on whatever the harness kept
// from the first (an agent process kept per conversation must still be there to answer it).
func checkSecondTurn(ctx context.Context, p taskProbe, prompt string) error {
	taskID, err := p.send(ctx, "arc-probe-14b", prompt)
	if err != nil {
		return err
	}
	state, task, err := p.await(ctx, taskID, 2*time.Minute)
	if err != nil {
		return err
	}
	if state != "completed" {
		return fmt.Errorf("the second turn (task %s) ended %s, want completed", taskID, state)
	}
	if !taskHasText(task, p.v1) {
		return fmt.Errorf("completed task %s carries no agent text: %.300v", taskID, task)
	}
	return nil
}

// checkCancel is ARC-15: a task cancelled while its turn runs (mockllm holds the model's answer)
// ends canceled.
func checkCancel(ctx context.Context, p taskProbe, slowPrompt string) error {
	taskID, err := p.send(ctx, "arc-probe-15", slowPrompt)
	if err != nil {
		return err
	}
	// Let the turn start: the cancel has to stop a turn, not a task nothing has picked up.
	deadline := time.Now().Add(30 * time.Second)
	for {
		state, _, err := p.get(ctx, taskID)
		if err != nil {
			return err
		}
		if terminalState(state) {
			return fmt.Errorf("task %s ended %s before it could be cancelled: the slow prompt did not hold the turn", taskID, state)
		}
		if state == "working" || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := p.cancel(ctx, taskID); err != nil {
		return err
	}
	state, _, err := p.await(ctx, taskID, 15*time.Second)
	if err != nil {
		return fmt.Errorf("after cancel: %w", err)
	}
	if state != "canceled" {
		return fmt.Errorf("cancelled task %s ended %s, want canceled", taskID, state)
	}
	return nil
}

// checkLongTurn is ARC-16: a turn that takes longer than the CLI caps the contract used to allow
// (mockllm holds the model's answer past them) still completes. ARC-18 is the same turn with the
// model call held as the guardian holds one for approval.
func checkLongTurn(ctx context.Context, p taskProbe, probe, prompt string, within time.Duration) error {
	taskID, err := p.send(ctx, probe, prompt)
	if err != nil {
		return err
	}
	state, _, err := p.await(ctx, taskID, within)
	if err != nil {
		return err
	}
	if state != "completed" {
		return fmt.Errorf("task %s ended %s, want completed", taskID, state)
	}
	return nil
}

// checkResubscribe is ARC-17: resubscribing to a finished task streams the task (as it now
// stands) and ends with its final status.
func checkResubscribe(ctx context.Context, c *http.Client, endpoint string, v1 bool, taskID string) error {
	if taskID == "" {
		return errors.New("no task to resubscribe to (ARC-14 failed)")
	}
	method := "tasks/resubscribe"
	if v1 {
		method = "SubscribeToTask"
	}
	events, err := streamResults(ctx, c, endpoint, map[string]any{"jsonrpc": "2.0", "id": "arc-probe-17", "method": method,
		"params": map[string]any{"id": taskID}}, "arc-probe-17")
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return errors.New("the stream carried no events")
	}
	first := events[0]
	if v1 {
		first, _ = first["task"].(map[string]any)
	}
	if id, _ := first["id"].(string); id != taskID {
		return fmt.Errorf("first event %.200v is not task %s", events[0], taskID)
	}
	last := events[len(events)-1]
	holder := last
	if v1 {
		if su, ok := last["statusUpdate"].(map[string]any); ok {
			holder = su
		} else if t, ok := last["task"].(map[string]any); ok {
			holder = t
		}
	}
	if !terminalState(taskState(holder)) {
		return fmt.Errorf("the stream ended on %.200v, not the task's final status", last)
	}
	return nil
}

// restartHarness restarts the harness, its workspace kept, and waits for its card again: ARC-21
// and ARC-21b check what it kept.
func restartHarness(ctx context.Context, c *http.Client, endpoint string, restart func(ctx context.Context) error) error {
	if err := restart(ctx); err != nil {
		return fmt.Errorf("restarting the harness: %w", err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := getJSON(ctx, c, endpoint+".well-known/agent-card.json"); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the harness did not come back within two minutes of its restart")
		}
		time.Sleep(time.Second)
	}
}

// checkDurableTask is ARC-21, after restartHarness: the harness still answers for a task that
// finished before (contract 0.3, §3a: a harness with a workspace keeps its tasks there).
func checkDurableTask(ctx context.Context, p taskProbe, taskID string) error {
	if taskID == "" {
		return errors.New("no finished task to look for after the restart (ARC-14 failed)")
	}
	state, _, err := p.get(ctx, taskID)
	if err != nil {
		return fmt.Errorf("after the restart: %w", err)
	}
	if state != "completed" {
		return fmt.Errorf("after the restart task %s is %s, want completed", taskID, state)
	}
	return nil
}

// checkTurnAfterRestart is ARC-21b, after restartHarness: the conversation goes on. A turn in
// the conversation ARC-14's task was in (every probe send carries no contextId) completes with
// the agent's text, whatever the agent kept of its session across the restart (an agent that
// resumes a saved session must find what it saved, its model URL included, still good).
func checkTurnAfterRestart(ctx context.Context, p taskProbe, prompt string) error {
	taskID, err := p.send(ctx, "arc-probe-21b", prompt)
	if err != nil {
		return fmt.Errorf("after the restart: %w", err)
	}
	state, task, err := p.await(ctx, taskID, 3*time.Minute)
	if err != nil {
		return fmt.Errorf("after the restart: %w", err)
	}
	if state != "completed" {
		return fmt.Errorf("after the restart a new turn (task %s) ended %s, want completed", taskID, state)
	}
	if !taskHasText(task, p.v1) {
		return fmt.Errorf("after the restart, completed task %s carries no agent text: %.300v", taskID, task)
	}
	return nil
}
