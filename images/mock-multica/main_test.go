package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func call(t *testing.T, ts *httptest.Server, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestRuntimeFlow(t *testing.T) {
	s := &server{token: "mul_test", workspace: "ws", runtimes: map[string]*runtime{}, issues: map[string]*issue{}, tasks: map[string]*task{}}
	ts := httptest.NewServer(s)
	defer ts.Close()

	if st, _ := call(t, ts, "POST", "/api/daemon/register", "wrong", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("register with a wrong token = %d", st)
	}
	st, reg := call(t, ts, "POST", "/api/daemon/register", "mul_test", map[string]any{"workspace_id": "ws", "daemon_id": "d1",
		"runtimes": []any{map[string]any{"name": "rt", "type": "agentidp", "version": "1", "status": "online"}}})
	if st != http.StatusOK {
		t.Fatalf("register = %d %v", st, reg)
	}
	rtID := reg["runtimes"].([]any)[0].(map[string]any)["id"].(string)
	// Registering again under the same daemon keeps the runtime's id.
	_, again := call(t, ts, "POST", "/api/daemon/register", "mul_test", map[string]any{"workspace_id": "ws", "daemon_id": "d1",
		"runtimes": []any{map[string]any{"name": "rt"}}})
	if again["runtimes"].([]any)[0].(map[string]any)["id"] != rtID {
		t.Error("a re-registration got a new runtime id")
	}

	_, queued := call(t, ts, "POST", "/mock/tasks", "", map[string]any{"runtime": "rt", "title": "Fix it", "description": "now"})
	taskID, issueID := queued["task_id"].(string), queued["issue_id"].(string)
	_, claimed := call(t, ts, "POST", "/api/daemon/tasks/claim", "mul_test", map[string]any{"daemon_id": "d1", "max_tasks": 5, "runtime_ids": []string{rtID}})
	tasks := claimed["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("claimed %v", claimed)
	}
	tok := tasks[0].(map[string]any)["auth_token"].(string)
	dispatched := tasks[0].(map[string]any)["dispatched_at"].(string)
	if _, again := call(t, ts, "POST", "/api/daemon/tasks/claim", "mul_test", map[string]any{"runtime_ids": []string{rtID}}); len(again["tasks"].([]any)) != 0 {
		t.Error("a task was claimed twice")
	}
	if st, _ := call(t, ts, "POST", "/api/daemon/tasks/"+taskID+"/start", "mul_test", map[string]any{"runtime_id": rtID, "dispatched_at": "2026-01-01T00:00:00Z"}); st != http.StatusConflict {
		t.Errorf("start with another dispatched_at = %d, want 409", st)
	}
	if st, _ := call(t, ts, "POST", "/api/daemon/tasks/"+taskID+"/start", "mul_test", map[string]any{"runtime_id": rtID, "dispatched_at": dispatched}); st != http.StatusOK {
		t.Errorf("start = %d", st)
	}
	if st, is := call(t, ts, "GET", "/api/issues/"+issueID, tok, nil); st != http.StatusOK || is["description"] != "now" {
		t.Errorf("issue read with the task token = %d %v", st, is)
	}
	if st, _ := call(t, ts, "GET", "/api/issues/"+issueID, "mul_test", nil); st != http.StatusUnauthorized {
		t.Errorf("issue read with the daemon token = %d, want 401", st)
	}
	call(t, ts, "POST", "/mock/tasks/"+taskID+"/cancel", "", nil)
	if _, st := call(t, ts, "GET", "/api/daemon/tasks/"+taskID+"/status", "mul_test", nil); st["status"] != "cancelled" {
		t.Errorf("status = %v", st)
	}
	call(t, ts, "POST", "/api/daemon/tasks/"+taskID+"/cancel-ack", "mul_test", nil)
	call(t, ts, "POST", "/api/daemon/tasks/"+taskID+"/usage", "mul_test", map[string]any{"usage": []any{map[string]any{"model": "m"}}})
	if st, _ := call(t, ts, "GET", "/api/issues/"+issueID, tok, nil); st != http.StatusUnauthorized {
		t.Errorf("issue read after the task ended = %d, want 401", st)
	}
	_, got := call(t, ts, "GET", "/mock/tasks/"+taskID, "", nil)
	if got["cancel_acked"] != true || len(got["usage"].([]any)) != 1 || got["late"].([]any)[0] != "usage" {
		t.Errorf("task = %v", got)
	}
}
