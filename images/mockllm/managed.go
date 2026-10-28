package main

// Anthropic's Managed Agents API, enough for the anthropicmanaged harness: agents (created and
// updated), environments, sessions, and a session's events (sent, and streamed as SSE). A
// session's agent answers a user.message the way handleChatCompletions does: with one call to an
// echo custom tool when the agent has one, then the tool's result; with the message echoed
// otherwise. The fail marker ends the turn with a session.error and retries_exhausted; the slow
// and held markers delay the answer, a user.interrupt ending the wait.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type maAgent struct {
	version int
	tools   []string // its custom tools' names
}

type maSession struct {
	mu        sync.Mutex
	tools     []string
	events    []map[string]any
	changed   chan struct{} // closed and replaced on each new event
	interrupt chan struct{}
}

var managed = struct {
	sync.Mutex
	agents   map[string]*maAgent
	sessions map[string]*maSession
}{agents: map[string]*maAgent{}, sessions: map[string]*maSession{}}

var maSeq atomic.Int64

func maID(prefix string) string { return prefix + "_mock" + strconv.FormatInt(maSeq.Add(1), 10) }

func maNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// customTools are the names of an agent's custom tools in a create or update body.
func customTools(raw []json.RawMessage) []string {
	var names []string
	for _, t := range raw {
		var tool struct{ Type, Name string }
		if json.Unmarshal(t, &tool) == nil && tool.Type == "custom" {
			names = append(names, tool.Name)
		}
	}
	return names
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func handleManagedAgents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string            `json:"name"`
		Model json.RawMessage   `json:"model"`
		Tools []json.RawMessage `json:"tools"`
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	id := r.PathValue("id")
	managed.Lock()
	defer managed.Unlock()
	if id == "" {
		id = maID("agent")
		managed.agents[id] = &maAgent{version: 1, tools: customTools(body.Tools)}
	} else if a, ok := managed.agents[id]; ok {
		a.version++
		if body.Tools != nil {
			a.tools = customTools(body.Tools)
		}
	} else {
		http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"no such agent"}}`, http.StatusNotFound)
		return
	}
	logRequest(r, "managed-agents.agents", string(body.Model), managed.agents[id].tools, false)
	writeJSON(w, map[string]any{"type": "agent", "id": id, "version": managed.agents[id].version, "name": body.Name,
		"model": body.Model, "created_at": maNow(), "updated_at": maNow()})
}

func handleManagedEnvironments(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	writeJSON(w, map[string]any{"type": "environment", "id": maID("env"), "name": body.Name, "created_at": maNow()})
}

func handleManagedSessions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Agent struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		} `json:"agent"`
		EnvironmentID string `json:"environment_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	managed.Lock()
	a, ok := managed.agents[body.Agent.ID]
	if !ok {
		managed.Unlock()
		http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"no such agent"}}`, http.StatusNotFound)
		return
	}
	id := maID("sesn")
	managed.sessions[id] = &maSession{tools: append([]string(nil), a.tools...), changed: make(chan struct{}), interrupt: make(chan struct{}, 1)}
	managed.Unlock()
	writeJSON(w, map[string]any{"type": "session", "id": id, "status": "idle", "environment_id": body.EnvironmentID,
		"agent": map[string]any{"type": "agent", "id": body.Agent.ID, "version": body.Agent.Version}, "created_at": maNow()})
}

func maLookup(w http.ResponseWriter, r *http.Request) *maSession {
	managed.Lock()
	s := managed.sessions[r.PathValue("id")]
	managed.Unlock()
	if s == nil {
		http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"no such session"}}`, http.StatusNotFound)
	}
	return s
}

// emit appends an event to the session's log, for its streams.
func (s *maSession) emit(event map[string]any) {
	if _, ok := event["id"]; !ok {
		event["id"] = maID("sevt")
	}
	event["processed_at"] = maNow()
	s.mu.Lock()
	s.events = append(s.events, event)
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func idle(reason string, extra map[string]any) map[string]any {
	stop := map[string]any{"type": reason}
	for k, v := range extra {
		stop[k] = v
	}
	return map[string]any{"type": "session.status_idle", "stop_reason": stop}
}

func handleManagedEvents(w http.ResponseWriter, r *http.Request) {
	s := maLookup(w, r)
	if s == nil {
		return
	}
	if r.Method == http.MethodGet {
		s.mu.Lock()
		data := append([]map[string]any(nil), s.events...)
		s.mu.Unlock()
		writeJSON(w, map[string]any{"data": data})
		return
	}
	var body struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, e := range body.Events {
		kind, _ := e["type"].(string)
		logRequest(r, "managed-agents."+kind, "", s.tools, kind == "user.custom_tool_result")
		s.emit(e)
		switch kind {
		case "user.message":
			go s.turn(eventText(e))
		case "user.custom_tool_result":
			s.emit(map[string]any{"type": "agent.message", "content": []map[string]any{{"type": "text", "text": echoPrefix + toolResultText(eventText(e))}}})
			s.emit(idle("end_turn", nil))
		case "user.interrupt":
			select {
			case s.interrupt <- struct{}{}:
			default:
			}
		}
	}
	writeJSON(w, map[string]any{"data": body.Events})
}

// eventText is the text of an event's content blocks.
func eventText(e map[string]any) string {
	var text strings.Builder
	blocks, _ := e["content"].([]any)
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok && m["type"] == "text" {
			s, _ := m["text"].(string)
			text.WriteString(s)
		}
	}
	return text.String()
}

// turn answers one user.message.
func (s *maSession) turn(text string) {
	s.emit(map[string]any{"type": "session.status_running"})
	if strings.Contains(text, failMarker) {
		s.emit(map[string]any{"type": "session.error", "error": map[string]any{"type": "unknown_error",
			"message": "mockllm: forced upstream failure", "retry_status": map[string]any{"type": "exhausted"}}})
		s.emit(idle("retries_exhausted", nil))
		return
	}
	if m := slowMarker.FindStringSubmatch(text); m != nil {
		secs, _ := strconv.Atoi(m[2])
		select {
		case <-time.After(time.Duration(min(secs, 1800)) * time.Second):
		case <-s.interrupt:
			s.emit(idle("end_turn", nil))
			return
		}
	}
	if name := toolFor(s.tools, text, nil); name != "" {
		var input map[string]any
		_ = json.Unmarshal([]byte(echoArguments(text)), &input)
		id := maID("sevt")
		s.emit(map[string]any{"id": id, "type": "agent.custom_tool_use", "name": name, "input": input})
		s.emit(idle("requires_action", map[string]any{"event_ids": []string{id}}))
		return
	}
	s.emit(map[string]any{"type": "agent.message", "content": []map[string]any{{"type": "text", "text": echoPrefix + text}}})
	s.emit(idle("end_turn", nil))
}

// handleManagedStream streams the session's events from the moment it opens, with a heartbeat
// comment while nothing happens.
func handleManagedStream(w http.ResponseWriter, r *http.Request) {
	s := maLookup(w, r)
	if s == nil {
		return
	}
	send := sseWriter(w)
	flusher, _ := w.(http.Flusher)
	s.mu.Lock()
	next := len(s.events)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	heartbeat := time.NewTicker(heldKeepalive)
	defer heartbeat.Stop()
	for {
		s.mu.Lock()
		pending, changed := s.events[next:], s.changed
		next = len(s.events)
		s.mu.Unlock()
		for _, e := range pending {
			send(fmt.Sprint(e["type"]), e)
		}
		select {
		case <-changed:
		case <-heartbeat.C:
			_, _ = w.Write([]byte(": mockllm: heartbeat\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}
