package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

func TestCommentTasksTheirFieldsAndTheWake(t *testing.T) {
	s := &server{token: "mul_test", workspace: "ws", runtimes: map[string]*runtime{}, issues: map[string]*issue{}, tasks: map[string]*task{}}
	ts := httptest.NewServer(s)
	defer ts.Close()
	_, reg := call(t, ts, "POST", "/api/daemon/register", "mul_test", map[string]any{"workspace_id": "ws", "daemon_id": "d1",
		"runtimes": []any{map[string]any{"name": "rt", "type": "agentidp"}}})
	rtID := reg["runtimes"].([]any)[0].(map[string]any)["id"].(string)

	// A WebSocket listening for the runtime: the upgrade by hand, as the double serves it.
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /api/daemon/ws?runtime_ids=%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer mul_test\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", rtID)
	br := bufio.NewReader(conn)
	if status, _ := br.ReadString('\n'); !strings.Contains(status, "101") {
		t.Fatalf("upgrade: %q", status)
	}
	for line, _ := br.ReadString('\n'); line != "\r\n"; line, _ = br.ReadString('\n') {
	}

	_, first := call(t, ts, "POST", "/mock/tasks", "", map[string]any{"runtime": "rt", "title": "T", "repos": []any{map[string]any{"url": "https://example.com/r"}},
		"agent": map[string]any{"custom_env": map[string]any{"A": "1"}}})
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil || head[0] != 0x81 {
		t.Fatalf("frame header %v %v", head, err)
	}
	payload := make([]byte, head[1])
	_, _ = io.ReadFull(br, payload)
	if !strings.Contains(string(payload), `"type":"daemon:task_available"`) || !strings.Contains(string(payload), rtID) {
		t.Errorf("frame %s", payload)
	}

	_, second := call(t, ts, "POST", "/mock/tasks", "", map[string]any{"runtime": "rt", "issue_id": first["issue_id"], "comment": "and the README", "comment_author": "ann"})
	if second["issue_id"] != first["issue_id"] {
		t.Errorf("a comment task is on its issue: %v", second)
	}
	_, claimed := call(t, ts, "POST", "/api/daemon/tasks/claim", "mul_test", map[string]any{"daemon_id": "d1", "max_tasks": 5, "runtime_ids": []string{rtID}})
	tasks := claimed["tasks"].([]any)
	one, two := tasks[0].(map[string]any), tasks[1].(map[string]any)
	if one["kind"] != "direct" || one["agent"].(map[string]any)["custom_env"].(map[string]any)["A"] != "1" || len(one["repos"].([]any)) != 1 {
		t.Errorf("first %v", one)
	}
	if two["kind"] != "comment" || two["trigger_comment_content"] != "and the README" || two["trigger_author_name"] != "ann" {
		t.Errorf("second %v", two)
	}
}
