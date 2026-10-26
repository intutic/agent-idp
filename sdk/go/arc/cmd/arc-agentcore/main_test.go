package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/intutic/agent-idp/sdk/go/arc"
)

// fakeImage answers /invocations as an AgentCore Runtime image does: JSON, or a stream when the
// prompt asks for one; it records each call's headers.
func fakeImage(t *testing.T, seen *http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			_, _ = w.Write([]byte(`{"status":"Healthy"}`))
		case "/invocations":
			*seen = r.Header.Clone()
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["prompt"] == "stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, chunk := range []string{`"one "`, `{"result":"two"}`, "[DONE]"} {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"result":"echo: %s"}`, body["prompt"])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAJSONAnswerCarriesTheSessionHeaders(t *testing.T) {
	var seen http.Header
	img := fakeImage(t, &seen)
	in := invoker{upstream: img.URL, promptField: "prompt", client: img.Client()}
	reply, err := in.reply(context.Background(), arc.Turn{Prompt: "hi", ContextID: "ctx-1", SessionID: "sess-1", Emit: func(arc.Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Text != "echo: hi" {
		t.Errorf("reply = %q, want the image's result", reply.Text)
	}
	if seen.Get(AgentCoreSessionHeader) != "ctx-1" || seen.Get(arc.SessionHeader) != "sess-1" {
		t.Errorf("headers = %v, want the conversation as the AgentCore session and the platform's session", seen)
	}
}

func TestAStreamedAnswerIsTheTurnsTextAsItArrives(t *testing.T) {
	var seen http.Header
	img := fakeImage(t, &seen)
	in := invoker{upstream: img.URL, promptField: "prompt", client: img.Client()}
	var emitted []string
	reply, err := in.reply(context.Background(), arc.Turn{Prompt: "stream", Emit: func(ev arc.Event) { emitted = append(emitted, ev.Text) }})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Text != "one two" || len(emitted) != 2 {
		t.Errorf("reply = %q, emitted %q: want each chunk as text, the whole the answer", reply.Text, emitted)
	}
}

func TestAnswerText(t *testing.T) {
	for raw, want := range map[string]string{
		`{"response":"a"}`: "a", `{"output":"b","x":1}`: "b", `"plain"`: "plain", `{"other":1}`: `{"other":1}`, "not json": "not json",
	} {
		if got := answerText([]byte(raw)); got != want {
			t.Errorf("answerText(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestWaitPingWaitsForTheImage(t *testing.T) {
	var seen http.Header
	img := fakeImage(t, &seen)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitPing(ctx, img.URL); err != nil {
		t.Fatal(err)
	}
	gone, cancelGone := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancelGone()
	if waitPing(gone, "http://127.0.0.1:1") == nil {
		t.Error("an image that never answers /ping is an error")
	}
}
