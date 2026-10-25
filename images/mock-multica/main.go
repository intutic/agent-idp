// mock-multica is the kind/CI stand-in for a Multica server, as far as a runtime sees one: the
// daemon API recorded in docs/ecosystem/multica-runtime-protocol.md (register, heartbeat, claim,
// the per-task calls, the issue read with a task's token), written from that document only (see
// docs/ecosystem/multica.md: no Multica code). A test drives it through /mock/:
//
//	POST /mock/tasks             {"runtime": "<name>", "title", "description", "instructions", "agent": {...},
//	                             "repos": [...], "issue_id", "comment", "comment_author"}
//	                             queues a task for the registered runtime: a new issue's, or with issue_id
//	                             and comment a "comment" task on that issue; agent is merged into the
//	                             claim's agent (custom_env, custom_args, mcp_config, skills);
//	                             answers {"task_id", "issue_id"}
//	GET  /mock/tasks/<id>        everything the runtime reported for the task
//	POST /mock/tasks/<id>/cancel cancels it, as the web app's cancel does
//	GET  /mock/runtimes          the registered runtimes and their last heartbeats
//
// The daemon API checks the bearer MOCK_MULTICA_TOKEN; an issue read checks the task's own token,
// which is refused once the task has ended. GET /api/daemon/ws is the runtimes' WebSocket: it
// sends daemon:task_available whenever a task is queued for one of them.
package main

import (
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455's handshake is SHA-1 by definition
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type runtime struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Type          string    `json:"type"`
	DaemonID      string    `json:"daemon_id"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
}

type issue struct {
	ID          string `json:"id"`
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// task is a task and everything its runtime reported.
type task struct {
	ID           string `json:"id"`
	RuntimeID    string `json:"runtime_id"`
	IssueID      string `json:"issue_id"`
	Instructions string `json:"-"`
	Token        string `json:"-"`
	// Agent, Repos, Kind and Comment* are what its claim carries besides the basics.
	Agent         map[string]any   `json:"-"`
	Repos         []map[string]any `json:"-"`
	Kind          string           `json:"-"`
	Comment       string           `json:"-"`
	CommentAuthor string           `json:"-"`
	Status        string           `json:"status"` // queued, dispatched, running, completed, failed, cancelled
	DispatchedAt  string           `json:"dispatched_at,omitempty"`
	Started       bool             `json:"started"`
	Session       map[string]any   `json:"session,omitempty"`
	Progress      []map[string]any `json:"progress"`
	Messages      []map[string]any `json:"messages"`
	Usage         []map[string]any `json:"usage"`
	Output        string           `json:"output,omitempty"`
	Error         string           `json:"error,omitempty"`
	FailReason    string           `json:"failure_reason,omitempty"`
	CancelAcked   bool             `json:"cancel_acked"`
	// Late is any report the runtime made after it ended the task (usage is expected there).
	Late []string `json:"late"`
}

func (t *task) ended() bool {
	return t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled"
}

type server struct {
	token     string
	workspace string

	mu       sync.Mutex
	runtimes map[string]*runtime
	issues   map[string]*issue
	tasks    map[string]*task
	order    []string // task ids, queued order
	issueSeq int
	// wakers are the open runtime WebSockets, by the runtime ids each listens for.
	wakers map[chan string][]string
}

// wake tells every WebSocket listening for runtime id that it has a task. Called with mu held.
func (s *server) wake(id string) {
	for ch, ids := range s.wakers {
		for _, x := range ids {
			if x == id {
				select {
				case ch <- id:
				default:
				}
			}
		}
	}
}

// serveWS is GET /api/daemon/ws?runtime_ids=...: a WebSocket that sends a daemon:task_available
// frame for each task queued for one of the runtimes (RFC 6455, text frames from the server only).
func (s *server) serveWS(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Sec-WebSocket-Key") == "" {
		reply(w, http.StatusBadRequest, map[string]any{"error": "a WebSocket upgrade is required"})
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		reply(w, http.StatusInternalServerError, map[string]any{"error": "no hijacking"})
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
	if rw.Flush() != nil {
		return
	}
	ch := make(chan string, 16)
	s.mu.Lock()
	if s.wakers == nil {
		s.wakers = map[chan string][]string{}
	}
	s.wakers[ch] = strings.Split(r.URL.Query().Get("runtime_ids"), ",")
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.wakers, ch)
		s.mu.Unlock()
	}()
	closed := make(chan struct{})
	go func() { // the client sends nothing the double reads; its going away ends the socket
		_, _ = io.Copy(io.Discard, rw)
		close(closed)
	}()
	for {
		select {
		case <-closed:
			return
		case id := <-ch:
			frame, _ := json.Marshal(map[string]any{"type": "daemon:task_available", "payload": map[string]any{"runtime_id": id}})
			if writeTextFrame(rw.Writer, frame) != nil || rw.Flush() != nil {
				return
			}
		}
	}
}

// writeTextFrame writes one unmasked text frame (payloads here are short).
func writeTextFrame(w io.Writer, payload []byte) error {
	header := []byte{0x81}
	switch n := len(payload); {
	case n < 126:
		header = append(header, byte(n))
	default:
		header = append(header, 126, byte(n>>8), byte(n))
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func decode(r *http.Request, v any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/healthz":
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	case strings.HasPrefix(p, "/mock/"):
		s.mock(w, r)
	case strings.HasPrefix(p, "/api/issues/") && r.Method == http.MethodGet:
		s.readIssue(w, r, strings.TrimPrefix(p, "/api/issues/"))
	case strings.HasPrefix(p, "/api/daemon/"):
		if bearer(r) != s.token {
			reply(w, http.StatusUnauthorized, map[string]any{"error": "invalid token"})
			return
		}
		if p == "/api/daemon/ws" {
			s.serveWS(w, r)
			return
		}
		s.daemon(w, r, strings.TrimPrefix(p, "/api/daemon/"))
	default:
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (s *server) daemon(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case p == "register" && r.Method == http.MethodPost:
		var req struct {
			WorkspaceID string `json:"workspace_id"`
			DaemonID    string `json:"daemon_id"`
			Runtimes    []struct {
				Name, Type, Version, Status string
			} `json:"runtimes"`
		}
		if err := decode(r, &req); err != nil || req.DaemonID == "" || len(req.Runtimes) == 0 {
			reply(w, http.StatusBadRequest, map[string]any{"error": "bad register body"})
			return
		}
		if req.WorkspaceID != s.workspace {
			reply(w, http.StatusForbidden, map[string]any{"error": "not a member of the workspace"})
			return
		}
		out := []any{}
		for _, spec := range req.Runtimes {
			var rt *runtime
			for _, existing := range s.runtimes {
				if existing.DaemonID == req.DaemonID && existing.Name == spec.Name {
					rt = existing
				}
			}
			if rt == nil {
				rt = &runtime{ID: newID(), Name: spec.Name, Type: spec.Type, DaemonID: req.DaemonID}
				s.runtimes[rt.ID] = rt
			}
			rt.LastHeartbeat = time.Now()
			out = append(out, map[string]any{"id": rt.ID, "name": rt.Name, "provider": rt.Type, "runtime_mode": "local",
				"status": "online", "workspace_id": s.workspace, "daemon_id": req.DaemonID})
		}
		reply(w, http.StatusOK, map[string]any{"repos": []any{}, "runtimes": out})
	case p == "heartbeat" && r.Method == http.MethodPost:
		var req struct {
			RuntimeID string `json:"runtime_id"`
		}
		_ = decode(r, &req)
		rt := s.runtimes[req.RuntimeID]
		if rt == nil {
			reply(w, http.StatusNotFound, map[string]any{"error": "runtime not found"})
			return
		}
		rt.LastHeartbeat = time.Now()
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	case p == "tasks/claim" && r.Method == http.MethodPost:
		var req struct {
			MaxTasks   int      `json:"max_tasks"`
			RuntimeIDs []string `json:"runtime_ids"`
		}
		_ = decode(r, &req)
		want := map[string]bool{}
		for _, id := range req.RuntimeIDs {
			want[id] = true
		}
		out := []any{}
		for _, id := range s.order {
			t := s.tasks[id]
			if len(out) >= max(req.MaxTasks, 1) {
				break
			}
			if t.Status != "queued" || !want[t.RuntimeID] {
				continue
			}
			t.Status = "dispatched"
			t.DispatchedAt = time.Now().UTC().Format(time.RFC3339Nano)
			is := s.issues[t.IssueID]
			agent := map[string]any{"id": "agent-1", "name": "mock agent", "instructions": t.Instructions,
				"custom_env": map[string]any{}, "custom_args": []any{}, "mcp_config": nil, "skills": []any{}}
			for k, v := range t.Agent {
				agent[k] = v
			}
			claimed := map[string]any{"id": t.ID, "runtime_id": t.RuntimeID, "workspace_id": s.workspace,
				"workspace_slug": "mock", "issue_id": is.ID, "issue_identifier": is.Identifier, "thread_name": is.Title,
				"agent": agent, "repos": t.Repos, "kind": t.Kind, "delivered_comment_ids": []any{},
				"auth_token": t.Token, "attempt": 1, "max_attempts": 1, "status": "dispatched", "dispatched_at": t.DispatchedAt}
			if t.Kind == "comment" {
				claimed["trigger_comment_content"], claimed["trigger_summary"] = t.Comment, t.Comment
				claimed["trigger_author_name"], claimed["trigger_author_type"] = t.CommentAuthor, "member"
			}
			out = append(out, claimed)
		}
		reply(w, http.StatusOK, map[string]any{"tasks": out})
	case strings.HasPrefix(p, "tasks/"):
		parts := strings.SplitN(strings.TrimPrefix(p, "tasks/"), "/", 2)
		if len(parts) != 2 {
			reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		s.taskCall(w, r, parts[0], parts[1])
	default:
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

// taskCall is one of a task's calls. Called with mu held.
func (s *server) taskCall(w http.ResponseWriter, r *http.Request, id, call string) {
	t := s.tasks[id]
	if t == nil {
		reply(w, http.StatusNotFound, map[string]any{"error": "task not found"})
		return
	}
	if call == "status" && r.Method == http.MethodGet {
		reply(w, http.StatusOK, map[string]any{"status": t.Status})
		return
	}
	if r.Method != http.MethodPost {
		reply(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var body map[string]any
	if err := decode(r, &body); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if t.ended() && call != "cancel-ack" {
		t.Late = append(t.Late, call)
	}
	switch call {
	case "start":
		if body["dispatched_at"] != t.DispatchedAt || t.Status != "dispatched" {
			reply(w, http.StatusConflict, map[string]any{"error": "task claim is stale or task is no longer startable"})
			return
		}
		t.Started = true
		if t.Status == "dispatched" {
			t.Status = "running"
		}
		reply(w, http.StatusOK, t)
	case "progress":
		t.Progress = append(t.Progress, body)
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	case "messages":
		for _, m := range body["messages"].([]any) {
			t.Messages = append(t.Messages, m.(map[string]any))
		}
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	case "session":
		t.Session = body
		w.WriteHeader(http.StatusNoContent)
	case "usage":
		for _, u := range body["usage"].([]any) {
			t.Usage = append(t.Usage, u.(map[string]any))
		}
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	case "complete":
		if t.Status == "running" {
			t.Status = "completed"
		}
		t.Output, _ = body["output"].(string)
		reply(w, http.StatusOK, t)
	case "fail":
		if t.Status == "running" || t.Status == "dispatched" {
			t.Status = "failed"
		}
		t.Error, _ = body["error"].(string)
		t.FailReason, _ = body["failure_reason"].(string)
		reply(w, http.StatusOK, t)
	case "cancel-ack":
		t.CancelAcked = true
		reply(w, http.StatusOK, map[string]any{"status": "ok"})
	default:
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (s *server) readIssue(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	is := s.issues[id]
	if is == nil {
		reply(w, http.StatusNotFound, map[string]any{"error": "issue not found"})
		return
	}
	tok := bearer(r)
	for _, t := range s.tasks {
		if t.IssueID == id && t.Token == tok && !t.ended() {
			reply(w, http.StatusOK, map[string]any{"id": is.ID, "identifier": is.Identifier, "title": is.Title,
				"description": is.Description, "status": "in_progress", "priority": "none", "labels": []any{}})
			return
		}
	}
	reply(w, http.StatusUnauthorized, map[string]any{"error": "invalid token"})
}

func (s *server) mock(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/mock/")
	switch {
	case p == "tasks" && r.Method == http.MethodPost:
		var req struct {
			Runtime, Title, Description, Instructions string
			Agent                                     map[string]any   `json:"agent"`
			Repos                                     []map[string]any `json:"repos"`
			IssueID                                   string           `json:"issue_id"`
			Comment                                   string           `json:"comment"`
			CommentAuthor                             string           `json:"comment_author"`
		}
		if err := decode(r, &req); err != nil {
			reply(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		var rt *runtime
		for _, x := range s.runtimes {
			if x.Name == req.Runtime {
				rt = x
			}
		}
		if rt == nil {
			reply(w, http.StatusNotFound, map[string]any{"error": "no runtime named " + req.Runtime + " is registered"})
			return
		}
		is, kind := s.issues[req.IssueID], "direct"
		switch {
		case req.IssueID != "" && is == nil:
			reply(w, http.StatusNotFound, map[string]any{"error": "no issue " + req.IssueID})
			return
		case is != nil:
			kind = "comment"
		default:
			s.issueSeq++
			is = &issue{ID: newID(), Identifier: "MOCK-" + itoa(s.issueSeq), Title: req.Title, Description: req.Description}
			s.issues[is.ID] = is
		}
		if req.Repos == nil {
			req.Repos = []map[string]any{}
		}
		t := &task{ID: newID(), RuntimeID: rt.ID, IssueID: is.ID, Instructions: req.Instructions, Token: "mat_" + strings.ReplaceAll(newID(), "-", ""),
			Status: "queued", Progress: []map[string]any{}, Messages: []map[string]any{}, Usage: []map[string]any{}, Late: []string{},
			Agent: req.Agent, Repos: req.Repos, Kind: kind, Comment: req.Comment, CommentAuthor: req.CommentAuthor}
		s.tasks[t.ID] = t
		s.order = append(s.order, t.ID)
		s.wake(rt.ID)
		reply(w, http.StatusOK, map[string]any{"task_id": t.ID, "issue_id": is.ID, "issue_identifier": is.Identifier})
	case p == "runtimes" && r.Method == http.MethodGet:
		out := []*runtime{}
		for _, rt := range s.runtimes {
			out = append(out, rt)
		}
		reply(w, http.StatusOK, out)
	case strings.HasPrefix(p, "tasks/"):
		rest := strings.TrimPrefix(p, "tasks/")
		id, action, _ := strings.Cut(rest, "/")
		t := s.tasks[id]
		if t == nil {
			reply(w, http.StatusNotFound, map[string]any{"error": "task not found"})
			return
		}
		switch {
		case action == "" && r.Method == http.MethodGet:
			reply(w, http.StatusOK, t)
		case action == "cancel" && r.Method == http.MethodPost:
			if !t.ended() {
				t.Status = "cancelled"
			}
			reply(w, http.StatusOK, t)
		default:
			reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	default:
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()
	s := &server{token: os.Getenv("MOCK_MULTICA_TOKEN"), workspace: os.Getenv("MOCK_MULTICA_WORKSPACE"),
		runtimes: map[string]*runtime{}, issues: map[string]*issue{}, tasks: map[string]*task{}}
	if s.token == "" || s.workspace == "" {
		log.Fatal("MOCK_MULTICA_TOKEN and MOCK_MULTICA_WORKSPACE must be set")
	}
	log.Printf("mock-multica listening on %s", *addr)
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
