package arc

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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

// fakeMCP is an MCP server with one "echo" tool that requires a bearer.
func fakeMCP(t *testing.T, token string) *httptest.Server {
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
		// A handshake-only (2025) server: anything but initialize needs the session it issued, so
		// a modern request is refused with a plain 400 and the client falls back.
		if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "s-1" {
			http.Error(w, "Bad Request: missing session", http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s-1")
			result = map[string]any{"protocolVersion": MCPLegacyProtocolVersion, "capabilities": map[string]any{}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "echo", "description": "Echoes text", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "reverse", "description": "Reverses text"},
			}}
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != "s-1" {
				t.Errorf("tools/call without the session the server issued")
			}
			args, _ := req.Params["arguments"].(map[string]any)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "mcp-echo: " + args["text"].(string)}}}
		}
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
	for _, tc := range []struct{ body, wantKey string }{
		{`{"jsonrpc":"2.0","id":"s","method":"message/stream","params":{"message":{"kind":"message","role":"user","messageId":"m","parts":[{"kind":"text","text":"hi"}]}}}`, "kind"},
		{`{"jsonrpc":"2.0","id":"s","method":"SendStreamingMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","parts":[{"text":"hi"}]}}}`, "message"},
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/", strings.NewReader(tc.body))
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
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
		_ = resp.Body.Close()
		if len(events) != 1 {
			t.Fatalf("%s: %d events, want the one message", tc.wantKey, len(events))
		}
		if _, ok := events[0][tc.wantKey]; !ok || !strings.Contains(mustJSON(events[0]), "echo: hi") {
			t.Errorf("event = %v", events[0])
		}
	}
}

func TestToolLoopOverMCP(t *testing.T) {
	mcp := fakeMCP(t, "tok")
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
