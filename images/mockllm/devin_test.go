package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func devinCall(t *testing.T, method, url string, body any) map[string]any {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, r)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %d", method, url, resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// devinAnswer waits for the session's next Devin message after `after` messages, and the session's
// waiting_for_user.
func devinAnswer(t *testing.T, base string, after int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		items := devinCall(t, http.MethodGet, base+"/messages", nil)["items"].([]any)
		s := devinCall(t, http.MethodGet, base, nil)
		if len(items) > after && s["status_detail"] == "waiting_for_user" {
			last := items[len(items)-1].(map[string]any)
			if last["source"] == "devin" {
				return last["message"].(string)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no answer")
	return ""
}

func TestDevinSessionsAnswerEachMessageAndEnd(t *testing.T) {
	mux := http.NewServeMux()
	devinRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, prefix := range []string{"", "/v1"} {
		api := srv.URL + prefix
		org := devinCall(t, http.MethodGet, api+"/v3/self", nil)["org_id"].(string)
		sessions := api + "/v3/organizations/" + org + "/sessions"
		made := devinCall(t, http.MethodPost, sessions, map[string]any{"prompt": "hello"})
		base := sessions + "/" + made["session_id"].(string)
		if got := devinAnswer(t, base, 1); got != echoPrefix+"hello" {
			t.Errorf("first answer %q", got)
		}
		devinCall(t, http.MethodPost, base+"/messages", map[string]any{"message": "again"})
		if got := devinAnswer(t, base, 3); got != echoPrefix+"again" {
			t.Errorf("second answer %q", got)
		}
		if s := devinCall(t, http.MethodDelete, base, nil); s["status"] != "exit" {
			t.Errorf("terminated: %v", s)
		}
	}
}

func TestDevinFailAndSlowMarkers(t *testing.T) {
	mux := http.NewServeMux()
	devinRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	sessions := srv.URL + "/v3/organizations/" + devinOrg + "/sessions"

	failed := sessions + "/" + devinCall(t, http.MethodPost, sessions, map[string]any{"prompt": failMarker})["session_id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for devinCall(t, http.MethodGet, failed, nil)["status"] != "error" {
		if time.Now().After(deadline) {
			t.Fatal("the fail marker did not end the session")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A slow session works until it is terminated, and never answers.
	slow := sessions + "/" + devinCall(t, http.MethodPost, sessions, map[string]any{"prompt": "mockllm-slow-600"})["session_id"].(string)
	time.Sleep(50 * time.Millisecond)
	if s := devinCall(t, http.MethodGet, slow, nil); s["status_detail"] != "working" {
		t.Errorf("slow session %v", s)
	}
	devinCall(t, http.MethodDelete, slow, nil)
	time.Sleep(50 * time.Millisecond)
	items := devinCall(t, http.MethodGet, slow+"/messages", nil)["items"].([]any)
	for _, m := range items {
		if strings.HasPrefix(m.(map[string]any)["message"].(string), echoPrefix) {
			t.Errorf("a terminated session answered: %v", m)
		}
	}
}
