package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newAdapter(t *testing.T, upstream http.Handler) *httptest.Server {
	t.Helper()
	gw := httptest.NewServer(upstream)
	t.Cleanup(gw.Close)
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("sk-virtual\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &adapter{gateway: gw.URL + "/llm/v1", model: "pool-team-coder", keyFile: keyFile, client: gw.Client()}
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestTagsListTheKeysModel(t *testing.T) {
	srv := newAdapter(t, http.NotFoundHandler())
	resp, err := http.Get(srv.URL + "/api/tags")
	if err != nil {
		t.Fatal(err)
	}
	var tags struct{ Models []struct{ Name string } }
	_ = json.NewDecoder(resp.Body).Decode(&tags)
	if len(tags.Models) != 1 || tags.Models[0].Name != "pool-team-coder" {
		t.Errorf("tags = %+v", tags)
	}
}

func TestForwardSetsKeyAndModel(t *testing.T) {
	var got struct {
		path, auth string
		body       map[string]any
	}
	srv := newAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"pool-team-coder:latest","messages":[{"role":"user","content":"hello"}],"stream":false}`))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(out), `"content":"hi"`) {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if got.path != "/llm/v1/chat/completions" || got.auth != "Bearer sk-virtual" || got.body["model"] != "pool-team-coder" {
		t.Errorf("upstream saw %s %q model %v", got.path, got.auth, got.body["model"])
	}
	if msgs, _ := got.body["messages"].([]any); len(msgs) != 1 {
		t.Errorf("the rest of the body was not kept: %v", got.body)
	}
}

func TestForwardStreams(t *testing.T) {
	release := make(chan struct{})
	srv := newAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	close(release)
	if err != nil || !strings.Contains(line, `"content":"a"`) {
		t.Errorf("the first chunk did not arrive before the stream ended: %q %v", line, err)
	}
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("content type %q", resp.Header.Get("Content-Type"))
	}
}

// Only chat completions go out on Puter's key: the router's other APIs are not the adapter's to reach.
func TestForwardsChatCompletionsOnly(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("forwarded %s %s", r.Method, r.URL.Path)
	})
	srv := newAdapter(t, upstream)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/files"}, {http.MethodPost, "/v1/fine_tuning/jobs"}, {http.MethodGet, "/v1/chat/completions"},
		{http.MethodPost, "/v1/batches"}, {http.MethodDelete, "/v1/models/x"},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(`{}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want refused", c.method, c.path, resp.StatusCode)
		}
	}
}

func TestRefusesANonObjectBody(t *testing.T) {
	srv := newAdapter(t, http.NotFoundHandler())
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`[1,2]`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status %d", resp.StatusCode)
	}
}
