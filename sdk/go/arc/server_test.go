package arc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// fakeModel answers chat completions: when offered a tool and not yet handed its result, it
// calls the first tool with {"text": <last user message>}; otherwise it answers
// "echo: <tool result or last user message>". It records the session header of each call.
type fakeModel struct {
	mu       sync.Mutex
	sessions []string
	requests [][]ChatMessage
}

func (m *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []ChatMessage `json:"messages"`
		Tools    []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	m.mu.Lock()
	m.sessions = append(m.sessions, r.Header.Get(SessionHeader))
	m.requests = append(m.requests, req.Messages)
	m.mu.Unlock()
	last := req.Messages[len(req.Messages)-1]
	lastUser := ""
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			lastUser = msg.Content
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if len(req.Tools) > 0 && last.Role != "tool" {
		args, _ := json.Marshal(map[string]string{"text": lastUser})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
				"id": "call-1", "type": "function", "function": map[string]any{"name": req.Tools[0].Function.Name, "arguments": string(args)}}},
		}}}})
		return
	}
	answer := lastUser
	if last.Role == "tool" {
		answer = last.Content
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "echo: " + answer}}}})
}

// fakeMCP is an MCP 2026-07-28 server with one "echo" tool that requires a bearer.
func fakeMCP(token string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if meta, _ := req.Params["_meta"].(map[string]any); meta["io.modelcontextprotocol/protocolVersion"] != MCPProtocolVersion {
			http.Error(w, "Bad Request: no 2026-07-28 _meta", http.StatusBadRequest)
			return
		}
		var result map[string]any
		switch req.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "echo", "description": "Echoes text", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "reverse", "description": "Reverses text"},
			}}
		case "tools/call":
			args, _ := req.Params["arguments"].(map[string]any)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "mcp-echo: " + args["text"].(string)}}}
		}
		result["resultType"] = "complete"
		// Answer as server-sent events: Streamable HTTP servers may.
		w.Header().Set("Content-Type", "text/event-stream")
		frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		_, _ = w.Write([]byte("event: message\ndata: " + string(frame) + "\n\n"))
	}))
}

func newTestServer(t *testing.T, rt *Runtime) (*httptest.Server, *fakeModel) {
	t.Helper()
	model := &fakeModel{}
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	rt.ModelBaseURL, rt.ModelName = ms.URL, "m"
	agent := Agent{Name: "test-agent", Description: "d", Version: "1",
		Reply: func(ctx context.Context, turn Turn) (Reply, error) {
			msgs := append([]ChatMessage{{Role: "system", Content: "s"}}, turn.History...)
			msgs = append(msgs, ChatMessage{Role: "user", Content: turn.Prompt})
			text, err := rt.Chat(ctx, msgs, turn.SessionID, rt.BoundTools(ctx))
			return Reply{Text: text, Metadata: map[string]any{"servedBy": "test"}}, err
		}}
	srv := httptest.NewServer(NewServer(rt, agent))
	t.Cleanup(srv.Close)
	rt.A2AURL = srv.URL + "/"
	return srv, model
}

func rpc(t *testing.T, url, body string, header http.Header) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding reply (status %d): %v", resp.StatusCode, err)
	}
	return out
}

func TestV03AndV10OnOneEndpoint(t *testing.T) {
	srv, model := newTestServer(t, &Runtime{})
	session := http.Header{SessionHeader: {"sess-1"}}

	v0 := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":"a","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m1","contextId":"ctx-1","parts":[{"kind":"text","text":"hello"}]}}}`, session)
	res, _ := v0["result"].(map[string]any)
	if res["kind"] != "message" || res["role"] != "agent" || res["contextId"] != "ctx-1" || v0["id"] != "a" {
		t.Fatalf("v0.3 message/send result = %v", v0)
	}
	parts := res["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "echo: hello" || res["metadata"].(map[string]any)["servedBy"] != "test" {
		t.Errorf("v0.3 reply = %v", res)
	}

	v1 := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":2,"method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m2","contextId":"ctx-1","parts":[{"text":"again"}]}}}`, session)
	msg, _ := v1["result"].(map[string]any)["message"].(map[string]any)
	if msg["role"] != "ROLE_AGENT" || msg["contextId"] != "ctx-1" || msg["parts"].([]any)[0].(map[string]any)["text"] != "echo: again" {
		t.Fatalf("v1.0 SendMessage result = %v", v1)
	}

	// The second turn, over the other protocol version, saw the first.
	second := model.requests[len(model.requests)-1]
	if len(second) != 4 || second[1].Content != "hello" || second[2].Content != "echo: hello" {
		t.Errorf("second turn's model call = %+v, want system, the first turn, then the prompt", second)
	}
	for _, s := range model.sessions {
		if s != "sess-1" {
			t.Errorf("model call carried session %q, want sess-1", s)
		}
	}
}

func TestUnknownMethodsAndMalformedBodies(t *testing.T) {
	srv, _ := newTestServer(t, &Runtime{})
	for _, method := range []string{"NoSuchMethod", "no/such-method"} {
		out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`, nil)
		if code := out["error"].(map[string]any)["code"]; code != float64(-32601) {
			t.Errorf("%s: error code %v, want -32601", method, code)
		}
	}
	out := rpc(t, srv.URL+"/", `{not json`, nil)
	if code := out["error"].(map[string]any)["code"]; code != float64(-32700) {
		t.Errorf("malformed: error code %v, want -32700", code)
	}
}

func TestStreamingInBothVersions(t *testing.T) {
	srv, _ := newTestServer(t, &Runtime{})
	for _, tc := range []struct{ name, body string }{
		{"v0.3", `{"jsonrpc":"2.0","id":"s","method":"message/stream","params":{"message":{"kind":"message","role":"user","messageId":"m","parts":[{"kind":"text","text":"hi"}]}}}`},
		{"v1.0", `{"jsonrpc":"2.0","id":"s","method":"SendStreamingMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"hi"}]}}}`},
	} {
		events := stream(t, srv.URL+"/", tc.body)
		// A stream follows the turn's task: the task, its working status, the reply as an
		// artifact, and the final status carrying the answer.
		if len(events) < 3 {
			t.Fatalf("%s: %d events, want the task, its updates and a final status: %v", tc.name, len(events), events)
		}
		last := mustJSON(events[len(events)-1])
		if !strings.Contains(last, "echo: hi") || !strings.Contains(strings.ToLower(last), "completed") {
			t.Errorf("%s: last event %s, want the completed status carrying the answer", tc.name, last)
		}
		if !strings.Contains(mustJSON(events), `"reply"`) {
			t.Errorf("%s: no reply artifact in %v", tc.name, events)
		}
	}
}

func stream(t *testing.T, url, body string) []map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type %q", ct)
	}
	var events []map[string]any
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
			var frame map[string]any
			_ = json.Unmarshal([]byte(strings.TrimSpace(data)), &frame)
			events = append(events, frame["result"].(map[string]any))
		}
	}
	return events
}

// taskServer serves an agent whose turns block until release is closed (or their context ends),
// emitting one tool step first.
func taskServer(t *testing.T, rt *Runtime) (*httptest.Server, chan struct{}, chan error) {
	t.Helper()
	release, ended := make(chan struct{}), make(chan error, 4)
	agent := Agent{Name: "slow", Reply: func(ctx context.Context, turn Turn) (Reply, error) {
		turn.Emit(Event{Kind: EventToolUse, Text: "looking", Data: map[string]any{"tool": "lookup"}})
		select {
		case <-release:
			turn.Emit(Event{Kind: EventText, Text: "done"})
			ended <- nil
			return Reply{Text: "done"}, nil
		case <-ctx.Done():
			ended <- ctx.Err()
			return Reply{}, ctx.Err()
		}
	}}
	srv := httptest.NewServer(NewServer(rt, agent))
	t.Cleanup(srv.Close)
	return srv, release, ended
}

func getTask(t *testing.T, url, id string) map[string]any {
	t.Helper()
	out := rpc(t, url, `{"jsonrpc":"2.0","id":"g","method":"GetTask","params":{"id":"`+id+`"}}`, nil)
	task, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("GetTask %s: %v", id, out)
	}
	return task
}

func awaitState(t *testing.T, url, id, state string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		task := getTask(t, url, id)
		if task["status"].(map[string]any)["state"] == state {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never reached %s: %v", id, state, task)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNonBlockingSendRunsATask(t *testing.T) {
	srv, release, ended := taskServer(t, &Runtime{})
	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"go"}]}}}`, nil)
	task := out["result"].(map[string]any)["task"].(map[string]any)
	id := task["id"].(string)
	awaitState(t, srv.URL+"/", id, "TASK_STATE_WORKING")
	close(release)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	done := awaitState(t, srv.URL+"/", id, "TASK_STATE_COMPLETED")
	if s := mustJSON(done); !strings.Contains(s, `"done"`) || !strings.Contains(s, `"agentidp.event":"tool-use"`) {
		t.Errorf("completed task %s should carry the answer and the tool step", s)
	}
}

func TestCancelStopsTheTurn(t *testing.T) {
	srv, _, ended := taskServer(t, &Runtime{})
	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"configuration":{"blocking":false},"message":{"kind":"message","role":"user","messageId":"m","parts":[{"kind":"text","text":"go"}]}}}`, nil)
	id := out["result"].(map[string]any)["id"].(string)
	awaitState(t, srv.URL+"/", id, "TASK_STATE_WORKING")
	rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":2,"method":"CancelTask","params":{"id":"`+id+`"}}`, nil)
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("turn ended with %v, want its context canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the turn kept running after CancelTask")
	}
	awaitState(t, srv.URL+"/", id, "TASK_STATE_CANCELED")
}

func TestTurnTimeoutFailsTheTask(t *testing.T) {
	srv, _, _ := taskServer(t, &Runtime{TurnTimeout: 200 * time.Millisecond})
	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"go"}]}}}`, nil)
	id := out["result"].(map[string]any)["task"].(map[string]any)["id"].(string)
	failed := awaitState(t, srv.URL+"/", id, "TASK_STATE_FAILED")
	if !strings.Contains(mustJSON(failed), "timeout") {
		t.Errorf("failed task %v should say the turn timed out", failed)
	}
	blocking := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":2,"method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m2","parts":[{"text":"go"}]}}}`, nil)
	if !strings.Contains(mustJSON(blocking["error"]), "timeout") {
		t.Errorf("a blocking send past the timeout answered %v, want an error naming it", blocking)
	}
}

func TestToolLoopOverMCP(t *testing.T) {
	mcp := fakeMCP("tok")
	defer mcp.Close()
	rt := &Runtime{Tools: []Tool{{Name: "search", URL: mcp.URL, Token: "tok", Protocol: "mcp", Allowed: []string{"echo"}}}}
	srv, model := newTestServer(t, rt)

	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"ping"}]}}}`, nil)
	msg := out["result"].(map[string]any)["message"].(map[string]any)
	if got := msg["parts"].([]any)[0].(map[string]any)["text"]; got != "echo: mcp-echo: ping" {
		t.Errorf("reply %q, want the model's answer from the tool's result", got)
	}
	if len(model.requests) != 2 {
		t.Errorf("%d model calls, want 2 (the call, then the answer)", len(model.requests))
	}

	card := rpcGet(t, srv.URL+"/.well-known/agent-card.json")
	if !strings.Contains(card, `"tool-search-echo"`) || strings.Contains(card, "reverse") {
		t.Errorf("card skills should list the allowed tool only: %s", card)
	}
}

func TestCardIsV03AndV10(t *testing.T) {
	srv, _ := newTestServer(t, &Runtime{GRPCPort: "9090"})
	var card map[string]any
	_ = json.Unmarshal([]byte(rpcGet(t, srv.URL+"/.well-known/agent-card.json")), &card)
	if card["url"] != srv.URL+"/" || card["protocolVersion"] != "0.3" || card["name"] != "test-agent" {
		t.Errorf("v0.3 fields: %v", card)
	}
	ifaces, _ := card["supportedInterfaces"].([]any)
	bindings := map[string]bool{}
	for _, i := range ifaces {
		m := i.(map[string]any)
		bindings[m["protocolBinding"].(string)+"/"+m["protocolVersion"].(string)] = true
	}
	for _, want := range []string{"JSONRPC/1.0", "JSONRPC/0.3", "GRPC/1.0"} {
		if !bindings[want] {
			t.Errorf("card lacks interface %s: %v", want, ifaces)
		}
	}
}

func TestInboundToken(t *testing.T) {
	srv, _ := newTestServer(t, &Runtime{InboundToken: "secret"})
	body := `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"x"}]}}}`
	if out := rpc(t, srv.URL+"/", body, nil); out["error"] == nil {
		t.Errorf("no token: %v, want an error", out)
	}
	if out := rpc(t, srv.URL+"/", body, http.Header{"Authorization": {"Bearer secret"}}); out["result"] == nil {
		t.Errorf("with the token: %v", out)
	}
	if card := rpcGet(t, srv.URL+"/.well-known/agent-card.json"); !strings.Contains(card, `"bearer"`) {
		t.Errorf("the card is open and names its scheme: %s", card)
	}
}

func TestGRPC(t *testing.T) {
	rt := &Runtime{InboundToken: "secret"}
	newTestServer(t, rt)
	s := NewServer(rt, Agent{Name: "g", Reply: func(_ context.Context, turn Turn) (Reply, error) {
		return Reply{Text: "grpc: " + turn.Prompt + " " + turn.SessionID}, nil
	}})
	gs, err := s.grpcServer(false)
	if err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()
	conn, err := grpc.NewClient("passthrough:///buf", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client := a2apb.NewA2AServiceClient(conn)
	req := &a2apb.SendMessageRequest{Message: &a2apb.Message{MessageId: "m", Role: a2apb.Role_ROLE_USER,
		Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "hi"}}}}}
	if _, err := client.SendMessage(context.Background(), req); err == nil {
		t.Error("gRPC without the token succeeded")
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer secret", "x-agentidp-session", "sess-g")
	resp, err := client.SendMessage(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetMessage().GetParts()[0].GetText(); got != "grpc: hi sess-g" {
		t.Errorf("gRPC reply %q", got)
	}
}

func rpcGet(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		b.WriteString(strings.TrimSpace(sc.Text()))
	}
	return b.String()
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestTurnCarriesTheRequestHeaders(t *testing.T) {
	var seen map[string][]string
	rt := &Runtime{}
	srv := httptest.NewServer(NewServer(rt, Agent{Name: "a", Description: "d", Version: "1",
		Reply: func(_ context.Context, turn Turn) (Reply, error) {
			seen = turn.Headers
			return Reply{Text: "ok"}, nil
		}}))
	defer srv.Close()
	rt.A2AURL = srv.URL + "/"
	rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"x"}]}}}`,
		http.Header{"X-Custom": {"v"}})
	if got := seen["x-custom"]; len(got) != 1 || got[0] != "v" {
		t.Errorf("turn headers = %v, want the request's, names lower-cased", seen)
	}
}

func TestATaskReportsTheGuardiansHolds(t *testing.T) {
	holdPoll = 20 * time.Millisecond
	t.Cleanup(func() { holdPoll = 2 * time.Second })
	var released atomic.Bool
	guardian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HoldsPath {
			holds := []Hold{}
			if !released.Load() && r.URL.Query().Get("session") == "s-1" {
				holds = append(holds, Hold{Namespace: "ns", Name: "req-1", Rule: "dlp", Reason: "a secret"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"holds": holds})
			return
		}
		for !released.Load() {
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"approved answer"}}]}`))
	}))
	t.Cleanup(guardian.Close)
	rt := &Runtime{ModelBaseURL: guardian.URL + "/v1", ModelName: "m"}
	srv := httptest.NewServer(NewServer(rt, Agent{Name: "held", Reply: func(ctx context.Context, turn Turn) (Reply, error) {
		text, err := rt.Chat(ctx, []ChatMessage{{Role: "user", Content: turn.Prompt}}, turn.SessionID, nil)
		return Reply{Text: text}, err
	}}))
	t.Cleanup(srv.Close)

	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"go"}]}}}`,
		http.Header{SessionHeader: {"s-1"}})
	id := out["result"].(map[string]any)["task"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(mustJSON(getTask(t, srv.URL+"/", id)), "waiting for approval ns/req-1") {
		if time.Now().After(deadline) {
			t.Fatalf("the hold never showed on the task: %v", getTask(t, srv.URL+"/", id))
		}
		time.Sleep(20 * time.Millisecond)
	}
	released.Store(true)
	done := awaitState(t, srv.URL+"/", id, "TASK_STATE_COMPLETED")
	if !strings.Contains(mustJSON(done), "approved answer") {
		t.Errorf("completed task %v", done)
	}
}

func TestTasksOutliveARestartInTheWorkspace(t *testing.T) {
	workspace := t.TempDir()
	// "hold" turns run until the test is done; any other turn answers at once. The held turn is the
	// one running at the "restart": the first server must have stopped writing to the workspace
	// before TempDir removes it, so cleanup releases the turn and waits for its task to end.
	hold, held := make(chan struct{}), make(chan struct{}, 1)
	agent := Agent{Name: "restart", Reply: func(ctx context.Context, turn Turn) (Reply, error) {
		if turn.Prompt != "hold" {
			return Reply{Text: "done"}, nil
		}
		held <- struct{}{}
		select {
		case <-hold:
			return Reply{Text: "released"}, nil
		case <-ctx.Done():
			return Reply{}, ctx.Err()
		}
	}}
	first := httptest.NewServer(NewServer(&Runtime{Workspace: workspace}, agent))
	out := rpc(t, first.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"go"}]}}}`, nil)
	done := out["result"].(map[string]any)["task"].(map[string]any)["id"].(string)
	awaitState(t, first.URL+"/", done, "TASK_STATE_COMPLETED")
	out = rpc(t, first.URL+"/", `{"jsonrpc":"2.0","id":2,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m2","parts":[{"text":"hold"}]}}}`, nil)
	running := out["result"].(map[string]any)["task"].(map[string]any)["id"].(string)
	<-held
	awaitState(t, first.URL+"/", running, "TASK_STATE_WORKING")
	t.Cleanup(func() {
		close(hold)
		awaitTerminal(t, first.URL+"/", running)
		first.Close()
	})

	second, _, _ := taskServer(t, &Runtime{Workspace: workspace}) // the restarted harness
	if got := awaitState(t, second.URL+"/", done, "TASK_STATE_COMPLETED"); !strings.Contains(mustJSON(got), `"done"`) {
		t.Errorf("the finished task came back without its answer: %v", got)
	}
	if got := awaitState(t, second.URL+"/", running, "TASK_STATE_FAILED"); !strings.Contains(mustJSON(got), "restarted") {
		t.Errorf("the task running at the restart should say why it failed: %v", got)
	}
}

// awaitTerminal waits until the task at url has ended, however it ended.
func awaitTerminal(t *testing.T, url, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		state := strings.ToUpper(mustJSON(getTask(t, url, id)["status"]))
		for _, end := range []string{"TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED"} {
			if strings.Contains(state, end) {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %s did not end", id)
}

func TestResubscribingToAnEndedTaskReplaysItsEnd(t *testing.T) {
	srv, release, ended := taskServer(t, &Runtime{})
	out := rpc(t, srv.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"configuration":{"returnImmediately":true},"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"go"}]}}}`, nil)
	id := out["result"].(map[string]any)["task"].(map[string]any)["id"].(string)
	close(release)
	<-ended
	awaitState(t, srv.URL+"/", id, "TASK_STATE_COMPLETED")
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":"r","method":"SubscribeToTask","params":{"id":"` + id + `"}}`,
		`{"jsonrpc":"2.0","id":"r","method":"tasks/resubscribe","params":{"id":"` + id + `"}}`,
	} {
		events := stream(t, srv.URL+"/", body)
		if len(events) != 2 {
			t.Fatalf("%s: %d events, want the task then its final status: %v", body, len(events), events)
		}
		if last := strings.ToLower(mustJSON(events[1])); !strings.Contains(last, "completed") {
			t.Errorf("last event %s, want the completed status", last)
		}
	}
}
