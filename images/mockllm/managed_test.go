package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// managedServer is mockllm's Managed Agents API on a test server.
func managedServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/agents", handleManagedAgents)
	mux.HandleFunc("POST /v1/agents/{id}", handleManagedAgents)
	mux.HandleFunc("POST /v1/environments", handleManagedEnvironments)
	mux.HandleFunc("POST /v1/sessions", handleManagedSessions)
	mux.HandleFunc("/v1/sessions/{id}/events", handleManagedEvents)
	mux.HandleFunc("GET /v1/sessions/{id}/events/stream", handleManagedStream)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, url string, body any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s: %d", url, resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// sessionEvents opens a session's stream and answers each SSE event's type and data, until the
// stream is closed.
func sessionEvents(t *testing.T, srv *httptest.Server, session string) <-chan map[string]any {
	t.Helper()
	resp, err := http.Get(srv.URL + "/v1/sessions/" + session + "/events/stream?beta=true")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	out := make(chan map[string]any, 32)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		event := ""
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				var e map[string]any
				_ = json.Unmarshal([]byte(v), &e)
				if e["type"] != event {
					e["sseEventMismatch"] = event
				}
				out <- e
			}
		}
	}()
	return out
}

// until reads events until an idle one, answering their types and the idle's stop reason.
func until(t *testing.T, events <-chan map[string]any) ([]string, string, []map[string]any) {
	t.Helper()
	var kinds []string
	var all []map[string]any
	for {
		select {
		case e := <-events:
			all = append(all, e)
			kinds = append(kinds, e["type"].(string))
			if _, bad := e["sseEventMismatch"]; bad {
				t.Errorf("event %v named %v on its SSE line", e["type"], e["sseEventMismatch"])
			}
			if e["type"] == "session.status_idle" {
				return kinds, e["stop_reason"].(map[string]any)["type"].(string), all
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no idle event; saw %v", kinds)
		}
	}
}

func userMessage(text string) map[string]any {
	return map[string]any{"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}}}
}

func newSession(t *testing.T, srv *httptest.Server, tools []map[string]any) string {
	t.Helper()
	agent := postJSON(t, srv.URL+"/v1/agents?beta=true", map[string]any{"name": "a", "model": "m", "tools": tools})
	if agent["version"].(float64) != 1 {
		t.Fatalf("agent %v", agent)
	}
	env := postJSON(t, srv.URL+"/v1/environments?beta=true", map[string]any{"name": "e"})
	session := postJSON(t, srv.URL+"/v1/sessions?beta=true", map[string]any{
		"agent": map[string]any{"type": "agent", "id": agent["id"], "version": 1}, "environment_id": env["id"]})
	return session["id"].(string)
}

func TestAManagedSessionEchoesAMessage(t *testing.T) {
	srv := managedServer(t)
	session := newSession(t, srv, nil)
	events := sessionEvents(t, srv, session)
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", userMessage("hello"))
	kinds, reason, all := until(t, events)
	if strings.Join(kinds, ",") != "user.message,session.status_running,agent.message,session.status_idle" || reason != "end_turn" {
		t.Fatalf("events %v, stop %s", kinds, reason)
	}
	text := all[2]["content"].([]any)[0].(map[string]any)["text"]
	if text != echoPrefix+"hello" {
		t.Errorf("answer %v", text)
	}
}

func TestAManagedAgentCallsItsEchoToolAndAnswersItsResult(t *testing.T) {
	srv := managedServer(t)
	session := newSession(t, srv, []map[string]any{{"type": "agent_toolset_20260401"}, {"type": "custom", "name": "agentidp_echo"}})
	events := sessionEvents(t, srv, session)
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", userMessage("tool check"))
	kinds, reason, all := until(t, events)
	if reason != "requires_action" || kinds[len(kinds)-2] != "agent.custom_tool_use" {
		t.Fatalf("events %v, stop %s", kinds, reason)
	}
	call := all[len(all)-2]
	if call["name"] != "agentidp_echo" || call["input"].(map[string]any)["text"] != "tool check" {
		t.Errorf("call %v", call)
	}
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", map[string]any{"events": []map[string]any{{
		"type": "user.custom_tool_result", "custom_tool_use_id": call["id"], "content": []map[string]any{{"type": "text", "text": "echoed"}}}}})
	_, reason, all = until(t, events)
	text := all[len(all)-2]["content"].([]any)[0].(map[string]any)["text"]
	if reason != "end_turn" || text != echoPrefix+"echoed" {
		t.Errorf("stop %s, answer %v", reason, text)
	}
}

func TestAManagedTurnFailsAndAnInterruptEndsAHeldOne(t *testing.T) {
	srv := managedServer(t)
	session := newSession(t, srv, nil)
	events := sessionEvents(t, srv, session)
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", userMessage("x "+failMarker))
	kinds, reason, _ := until(t, events)
	if reason != "retries_exhausted" || kinds[len(kinds)-2] != "session.error" {
		t.Fatalf("events %v, stop %s", kinds, reason)
	}
	start := time.Now()
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", userMessage("wait mockllm-held-600"))
	time.Sleep(100 * time.Millisecond)
	postJSON(t, srv.URL+"/v1/sessions/"+session+"/events?beta=true", map[string]any{"events": []map[string]any{{"type": "user.interrupt"}}})
	kinds, reason, _ = until(t, events)
	if reason != "end_turn" || time.Since(start) > 3*time.Second || strings.Contains(strings.Join(kinds, ","), "agent.message") {
		t.Errorf("events %v, stop %s after %s", kinds, reason, time.Since(start))
	}
}

func TestAManagedAgentUpdateIsANewVersion(t *testing.T) {
	srv := managedServer(t)
	agent := postJSON(t, srv.URL+"/v1/agents?beta=true", map[string]any{"name": "a", "model": "m"})
	updated := postJSON(t, srv.URL+"/v1/agents/"+agent["id"].(string)+"?beta=true", map[string]any{"version": 1, "tools": []map[string]any{{"type": "custom", "name": "agentidp_echo"}}})
	if updated["version"].(float64) != 2 || updated["id"] != agent["id"] {
		t.Errorf("updated %v", updated)
	}
}
