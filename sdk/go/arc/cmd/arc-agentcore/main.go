// Command arc-agentcore serves the Agent Runtime Contract for an image written to the AWS Bedrock
// AgentCore Runtime contract: an HTTP server on 8080 with POST /invocations and GET /ping. It
// runs beside that image in the agent's sandbox (HarnessClass spec.bridge) and serves A2A on
// ARC_PORT (the class's a2aPort); each turn is one /invocations call to the image on localhost.
//
// A turn's body is {"prompt": <text>} (ARC_AGENTCORE_PROMPT_FIELD names another field), its
// conversation the AgentCore session (X-Amzn-Bedrock-AgentCore-Runtime-Session-Id, the A2A
// contextId), and it carries the platform's x-agentidp-session, for an image that forwards it on
// its model calls as the contract asks. A streamed answer (text/event-stream) is the turn's text
// as it arrives; a JSON one is read for its answer field (result, response, output, text,
// message), else taken whole. A cancel or the turn timeout ends the call.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/intutic/agent-idp/sdk/go/arc"
)

// AgentCoreSessionHeader names the AgentCore Runtime session an invocation belongs to.
const AgentCoreSessionHeader = "X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"

// pingWait bounds how long the bridge waits for the image to answer /ping before serving.
const pingWait = 5 * time.Minute

// invoker calls one AgentCore Runtime image.
type invoker struct {
	upstream    string // http://127.0.0.1:8080
	promptField string
	client      *http.Client
}

// answerFields are where a JSON /invocations answer carries its text, in the order tried.
var answerFields = []string{"result", "response", "output", "text", "message"}

func (in invoker) reply(ctx context.Context, turn arc.Turn) (arc.Reply, error) {
	body, err := json.Marshal(map[string]any{in.promptField: turn.Prompt})
	if err != nil {
		return arc.Reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.upstream+"/invocations", bytes.NewReader(body))
	if err != nil {
		return arc.Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	session := turn.ContextID
	if session == "" {
		session = turn.SessionID
	}
	if session != "" {
		req.Header.Set(AgentCoreSessionHeader, session)
	}
	if turn.SessionID != "" {
		req.Header.Set(arc.SessionHeader, turn.SessionID)
	}
	resp, err := in.client.Do(req)
	if err != nil {
		return arc.Reply{}, fmt.Errorf("the AgentCore image is unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return arc.Reply{}, fmt.Errorf("/invocations returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return streamed(resp.Body, turn.Emit)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return arc.Reply{}, err
	}
	return arc.Reply{Text: answerText(raw)}, nil
}

// answerText is a JSON answer's text: its first answer field that is a string, a JSON string
// itself, or the body whole.
func answerText(raw []byte) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, f := range answerFields {
			if s, ok := obj[f].(string); ok {
				return s
			}
		}
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

// streamed follows a text/event-stream answer: each event's data (a JSON string, an object's
// answer field, or the raw text) is answer text, emitted as it arrives.
func streamed(body io.Reader, emit func(arc.Event)) (arc.Reply, error) {
	var text strings.Builder
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		chunk := answerText([]byte(data))
		text.WriteString(chunk)
		emit(arc.Event{Kind: arc.EventText, Text: chunk})
	}
	if err := sc.Err(); err != nil {
		return arc.Reply{}, fmt.Errorf("reading the streamed answer: %w", err)
	}
	return arc.Reply{Text: text.String()}, nil
}

// waitPing waits until the image answers /ping, or ctx ends.
func waitPing(ctx context.Context, upstream string) error {
	for {
		resp, err := http.Get(upstream + "/ping") //nolint:noctx // bounded by the loop's own deadline
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("the AgentCore image never answered /ping")
		case <-time.After(time.Second):
		}
	}
}

func main() {
	upstream := strings.TrimRight(envOr("ARC_AGENTCORE_UPSTREAM", "http://127.0.0.1:8080"), "/")
	in := invoker{upstream: upstream, promptField: envOr("ARC_AGENTCORE_PROMPT_FIELD", "prompt"),
		// No deadline of its own: a turn ends with its timeout or its cancel (ARC-16).
		client: &http.Client{}}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ready, cancel := context.WithTimeout(ctx, pingWait)
	if err := waitPing(ready, upstream); err != nil {
		cancel()
		log.Fatal(err)
	}
	cancel()
	rt := arc.FromEnv("")
	srv := arc.NewServer(rt, arc.Agent{
		Name:        envOr("ARC_AGENTCORE_NAME", "agentcore"),
		Description: "An AWS Bedrock AgentCore Runtime image, served to the Agent Runtime Contract by arc-agentcore.",
		Version:     "0.1.0",
		Reply:       in.reply,
	})
	addr := ":" + envOr("ARC_PORT", "8081")
	log.Printf("arc-agentcore: serving the contract on %s for the AgentCore image at %s", addr, upstream)
	if err := srv.ListenAndServe(ctx, addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
