package main

// Devin's API (v3), enough for the devin harness: the key's identity, sessions (created, read and
// terminated), and a session's messages (listed and sent). A session answers each user message the
// way handleChatCompletions does with no tools: the message echoed, after which it waits for the
// user. The fail marker ends the session with an error; the slow and held markers keep it working
// that long, a terminate ending the wait. Each route is served under /v1 too, for a harness given
// the mock's OpenAI base URL (the conformance run gives every harness one).

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const devinOrg = "org-mockllm"

type devinSession struct {
	mu       sync.Mutex
	status   string // running, exit, error
	detail   string // working, waiting_for_user
	messages []map[string]any
	ended    chan struct{} // closed when the session is terminated
}

var devin = struct {
	sync.Mutex
	sessions map[string]*devinSession
}{sessions: map[string]*devinSession{}}

func devinRoutes(mux *http.ServeMux) {
	for _, prefix := range []string{"", "/v1"} {
		mux.HandleFunc("GET "+prefix+"/v3/self", handleDevinSelf)
		mux.HandleFunc("POST "+prefix+"/v3/organizations/{org}/sessions", handleDevinCreate)
		mux.HandleFunc(prefix+"/v3/organizations/{org}/sessions/{id}", handleDevinSession)
		mux.HandleFunc(prefix+"/v3/organizations/{org}/sessions/{id}/messages", handleDevinMessages)
	}
}

func handleDevinSelf(w http.ResponseWriter, r *http.Request) {
	logRequest(r, "devin.self", "", nil, false)
	writeJSON(w, map[string]any{"principal_type": "service_user", "service_user_id": "mockllm",
		"service_user_name": "mockllm", "org_id": devinOrg})
}

func handleDevinCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Prompt    string `json:"prompt"`
		DevinMode string `json:"devin_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Prompt == "" {
		http.Error(w, `{"title":"Unprocessable Content","status":422,"detail":"prompt is required"}`, http.StatusUnprocessableEntity)
		return
	}
	logRequest(r, "devin.sessions", body.DevinMode, nil, false)
	id := maID("devin")
	s := &devinSession{status: "running", detail: "working", ended: make(chan struct{})}
	devin.Lock()
	devin.sessions[id] = s
	devin.Unlock()
	s.say("user", body.Prompt)
	go s.answer(body.Prompt)
	writeJSON(w, devinSessionBody(id, s))
}

func devinLookup(w http.ResponseWriter, r *http.Request) (string, *devinSession) {
	id := strings.TrimPrefix(r.PathValue("id"), "devin-")
	devin.Lock()
	s := devin.sessions["devin-"+id]
	if s == nil {
		s = devin.sessions[id]
	}
	devin.Unlock()
	if s == nil {
		http.Error(w, `{"title":"Not Found","status":404,"detail":"no such session"}`, http.StatusNotFound)
	}
	return r.PathValue("id"), s
}

func handleDevinSession(w http.ResponseWriter, r *http.Request) {
	id, s := devinLookup(w, r)
	if s == nil {
		return
	}
	logRequest(r, "devin.session", "", nil, false)
	if r.Method == http.MethodDelete {
		s.mu.Lock()
		if s.status != "exit" {
			s.status, s.detail = "exit", ""
			close(s.ended)
		}
		s.mu.Unlock()
	}
	writeJSON(w, devinSessionBody(id, s))
}

func handleDevinMessages(w http.ResponseWriter, r *http.Request) {
	_, s := devinLookup(w, r)
	if s == nil {
		return
	}
	logRequest(r, "devin.messages", "", nil, false)
	if r.Method == http.MethodPost {
		var body struct {
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Message == "" {
			http.Error(w, `{"title":"Unprocessable Content","status":422,"detail":"message is required"}`, http.StatusUnprocessableEntity)
			return
		}
		s.mu.Lock()
		s.detail = "working"
		s.mu.Unlock()
		s.say("user", body.Message)
		go s.answer(body.Message)
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	s.mu.Lock()
	items := append([]map[string]any(nil), s.messages...)
	s.mu.Unlock()
	writeJSON(w, map[string]any{"items": items, "has_next_page": false, "end_cursor": nil})
}

func devinSessionBody(id string, s *devinSession) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var detail any
	if s.detail != "" {
		detail = s.detail
	}
	return map[string]any{"session_id": id, "url": "https://app.devin.ai/sessions/" + strings.TrimPrefix(id, "devin-"),
		"status": s.status, "status_detail": detail, "tags": []string{}, "org_id": devinOrg,
		"created_at": time.Now().Unix(), "updated_at": time.Now().Unix(), "acus_consumed": 0, "pull_requests": []any{}}
}

func (s *devinSession) say(source, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, map[string]any{"event_id": maID("evt"), "source": source, "message": text,
		"created_at": time.Now().Unix()})
}

// answer is the session's turn on one user message.
func (s *devinSession) answer(text string) {
	if strings.Contains(text, failMarker) {
		s.mu.Lock()
		s.status, s.detail = "error", "error"
		s.mu.Unlock()
		return
	}
	if m := slowMarker.FindStringSubmatch(text); m != nil {
		secs, _ := strconv.Atoi(m[2])
		select {
		case <-time.After(time.Duration(min(secs, 1800)) * time.Second):
		case <-s.ended:
			return
		}
	}
	s.say("devin", echoPrefix+text)
	s.mu.Lock()
	if s.status == "running" {
		s.detail = "waiting_for_user"
	}
	s.mu.Unlock()
}
