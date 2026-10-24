package main

import (
	"context"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// kagentConfig is a byo agent config as kagent 1.0.0-alpha16 compiles it for an agent of this
// platform: the protobuf JSON form of kagent.config.v1.ADKConfig, with an OpenAI-compatible
// model on LiteLLM whose key is the caller's token (api_key_passthrough), the template's system
// prompt, and one MCP server whose Secret-backed bearer kagent holds in an env var. Parsed with
// kagent's own generated types, so a schema change in a kagent bump fails here first.
const kagentConfig = `{
  "runtime": {},
  "agent": {
    "name": "coding_helper",
    "model": {"model": "mockllm", "headers": {"X-Tenant": "acme"}, "api_key_passthrough": true,
              "openai": {"base_url": "http://litellm.agentidp-system.svc.cluster.local:4000/v1"}},
    "description": "d",
    "instruction": "Answer briefly.",
    "http_tools": [
      {"params": {"url": "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp",
                  "headers": {"Authorization": "Bearer __KAGENT_ENV[KAGENT_CREDENTIAL_AB12]__"}},
       "tools": ["reverse", "echo"]},
      {"params": {"url": "http://mock-mcp.other.svc.cluster.local:8080/mcp"}}
    ],
    "stream": true
  }
}`

func mustParse(t *testing.T, raw string) *configv1.ADKConfig {
	t.Helper()
	cfg, err := parseConfig([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestHarnessEnvFromKagentConfig(t *testing.T) {
	cfg := mustParse(t, kagentConfig)
	model, err := readModel(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if model.Name != "mockllm" || model.Root != "http://litellm.agentidp-system.svc.cluster.local:4000" || !model.Passthrough || model.Headers["X-Tenant"] != "acme" {
		t.Errorf("model = %+v", model)
	}
	// kagent puts its inert placeholder in the variable; Substrate's egress gateway writes the real
	// Secret into the header on the way out.
	getenv := func(k string) string {
		return map[string]string{"KAGENT_CREDENTIAL_AB12": "kagent-credential-injected"}[k]
	}
	env := harnessEnv(cfg, model, "http://127.0.0.1:4555", 8080,
		[]string{"KAGENT_CONFIG_JSON=x", "KAGENT_AGENT_CARD_JSON=y", "PORT=80", "SSL_CERT_FILE=/run/kagent/egress/trust-bundle.pem", "AGENTIDP_A2A_URL=http://gw/a2a/ns/a/"},
		getenv)
	want := []string{
		"SSL_CERT_FILE=/run/kagent/egress/trust-bundle.pem",
		"AGENTIDP_A2A_URL=http://gw/a2a/ns/a/",
		"PORT=8080",
		"AGENTIDP_MODEL_BASE_URL=http://127.0.0.1:4555/v1",
		"AGENTIDP_MODEL_NAME=mockllm",
		"AGENTIDP_SYSTEM_MESSAGE=Answer briefly.",
		"AGENTIDP_WORKSPACE=/data",
		"TOOL_MOCK_MCP_URL=http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp",
		"TOOL_MOCK_MCP_PROTOCOL=mcp",
		"TOOL_MOCK_MCP_TOKEN=kagent-credential-injected",
		"TOOL_MOCK_MCP_TOOLS=echo,reverse",
		"TOOL_MOCK_MCP_2_URL=http://mock-mcp.other.svc.cluster.local:8080/mcp",
		"TOOL_MOCK_MCP_2_PROTOCOL=mcp",
	}
	if !slices.Equal(env, want) {
		t.Errorf("env =\n%s\nwant\n%s", strings.Join(env, "\n"), strings.Join(want, "\n"))
	}
}

func TestReadModelRefusesWhatItCannotProxy(t *testing.T) {
	for raw, want := range map[string]string{
		`{"agent":{"name":"a"}}`:                                                              "no model",
		`{"agent":{"name":"a","model":{"model":"m","openai":{}}}}`:                            "no base_url",
		`{"agent":{"name":"a","model":{"model":"m","gemini":{}}}}`:                            "not supported",
		`{"agent":{"name":"a","model":{"model":"m","anthropic":{"base_url":"http://x/v1"}}}}`: "",
		`{"agent":{"name":"a","model":{"model":"m","openai":{"base_url":"http://x/v1"}},
		  "sse_tools":[{"params":{"url":"http://legacy/sse"}}]}}`: "speaks SSE",
	} {
		_, err := readModel(mustParse(t, raw))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: err = %v, want %q", raw, err, want)
		}
	}
}

func TestModelProxyAddsTheSessionsBearer(t *testing.T) {
	var gotPath, gotAuth, gotTenant string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotTenant = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Tenant")
	}))
	defer upstream.Close()
	keys := &bearers{}
	keys.set("ctx-1", "Bearer sk-session-1")
	proxy, err := modelProxy(modelTarget{Root: upstream.URL, Headers: map[string]string{"X-Tenant": "acme"}, Passthrough: true}, keys)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "ctx-1")
	req.Header.Set("Authorization", "Bearer harness-has-no-credential")
	if _, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-session-1" || gotTenant != "acme" {
		t.Errorf("upstream saw path=%q auth=%q tenant=%q", gotPath, gotAuth, gotTenant)
	}

	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "ctx-unknown")
	req.Header.Set("Authorization", "Bearer placeholder")
	_, _ = http.DefaultClient.Do(req)
	if gotAuth != "Bearer placeholder" {
		t.Errorf("a session with no bearer keeps the harness's header for the egress gateway: %q", gotAuth)
	}
}

// fakeHarness is a harness's A2A v1.0 server: it answers "echo: <text>" and records the session
// header and context of each call.
type fakeHarness struct {
	mu       sync.Mutex
	sessions []string
	contexts []string
	fail     bool
}

func (h *fakeHarness) execute(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		h.mu.Lock()
		if v, ok := ec.ServiceParams.Get(sessionHeader); ok {
			h.sessions = append(h.sessions, v[0])
		}
		h.contexts = append(h.contexts, ec.ContextID)
		h.mu.Unlock()
		if h.fail {
			yield(nil, a2a.ErrInternalError)
			return
		}
		reply := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("echo: "+text(ec.Message.Parts)))
		reply.ContextID = ec.ContextID
		yield(reply, nil)
	}
}

func startHarness(t *testing.T, h *fakeHarness) string {
	t.Helper()
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(a2asrv.AgentExecutorFunc(h.execute))))
	t.Cleanup(srv.Close)
	return srv.URL + "/"
}

func collect(t *testing.T, seq iter.Seq2[a2a.Event, error]) []a2a.Event {
	t.Helper()
	var out []a2a.Event
	for ev, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestExecutorAnswersInKagentsTask(t *testing.T) {
	h := &fakeHarness{}
	keys := &bearers{}
	e := newExecutor(startHarness(t, h), keys)
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))
	ec := &a2asrv.ExecutorContext{Message: msg, TaskID: "kagent-task-1", ContextID: "kagent-ctx-1",
		ServiceParams: a2asrv.NewServiceParams(map[string][]string{"authorization": {"Bearer sk-session-1"}})}

	events := collect(t, e.Execute(context.Background(), ec))
	if len(events) != 2 {
		t.Fatalf("events = %d, want submitted then completed", len(events))
	}
	if task, ok := events[0].(*a2a.Task); !ok || task.ID != "kagent-task-1" || task.ContextID != "kagent-ctx-1" || task.Status.State != a2a.TaskStateSubmitted {
		t.Errorf("first event = %#v", events[0])
	}
	done, ok := events[1].(*a2a.TaskStatusUpdateEvent)
	if !ok || done.Status.State != a2a.TaskStateCompleted || done.TaskID != "kagent-task-1" || done.ContextID != "kagent-ctx-1" {
		t.Fatalf("last event = %#v", events[1])
	}
	if got := text(done.Status.Message.Parts); got != "echo: hello" || done.Status.Message.TaskID != "kagent-task-1" {
		t.Errorf("answer %q in task %q", got, done.Status.Message.TaskID)
	}
	if !slices.Equal(h.sessions, []string{"kagent-ctx-1"}) || !slices.Equal(h.contexts, []string{"kagent-ctx-1"}) {
		t.Errorf("the harness saw sessions %v, contexts %v", h.sessions, h.contexts)
	}
	if keys.get("kagent-ctx-1") != "" {
		t.Error("the session's bearer outlived its turn")
	}
}

func TestExecutorReportsAFailedHarness(t *testing.T) {
	e := newExecutor(startHarness(t, &fakeHarness{fail: true}), &bearers{})
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("x")), TaskID: "t", ContextID: "c"}
	events := collect(t, e.Execute(context.Background(), ec))
	done := events[len(events)-1].(*a2a.TaskStatusUpdateEvent)
	if done.Status.State != a2a.TaskStateFailed || !strings.Contains(text(done.Status.Message.Parts), "harness failed") {
		t.Errorf("last event = %#v", done)
	}
	cancel := collect(t, e.Cancel(context.Background(), ec))
	if cancel[0].(*a2a.TaskStatusUpdateEvent).Status.State != a2a.TaskStateCanceled {
		t.Errorf("cancel = %#v", cancel[0])
	}
}

// stepHarness is a harness that runs each turn as a task: one tool step, then (unless the turn
// is cancelled first) the answer once release is closed.
type stepHarness struct {
	release  chan struct{}
	canceled chan a2a.TaskID
}

func (h *stepHarness) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
			return
		}
		step := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewDataPart(map[string]any{"agentidp.event": map[string]any{"kind": "tool-use"}}))
		step.Metadata = map[string]any{"agentidp.event": "tool-use", "agentidp.seq": 1}
		if !yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, step), nil) {
			return
		}
		select {
		case <-h.release:
			yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart("done"))), nil)
		case <-ctx.Done():
		}
	}
}

func (h *stepHarness) Cancel(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		h.canceled <- ec.TaskID
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCanceled, nil), nil)
	}
}

func startStepHarness(t *testing.T) (*stepHarness, string) {
	t.Helper()
	h := &stepHarness{release: make(chan struct{}), canceled: make(chan a2a.TaskID, 1)}
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(h)))
	t.Cleanup(srv.Close)
	return h, srv.URL + "/"
}

func TestExecutorRelaysTheHarnessSteps(t *testing.T) {
	h, url := startStepHarness(t)
	e := newExecutor(url, &bearers{})
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("go")), TaskID: "kt", ContextID: "kc"}
	close(h.release)
	events := collect(t, e.Execute(context.Background(), ec))
	if len(events) != 3 {
		t.Fatalf("events = %d (%v), want submitted, the tool step, completed", len(events), events)
	}
	step, ok := events[1].(*a2a.TaskStatusUpdateEvent)
	if !ok || step.Status.State != a2a.TaskStateWorking || step.TaskID != "kt" || step.Status.Message.Metadata["agentidp.event"] != "tool-use" {
		t.Errorf("step = %#v, want a working update in kagent's task carrying the step", events[1])
	}
	done := events[2].(*a2a.TaskStatusUpdateEvent)
	if done.Status.State != a2a.TaskStateCompleted || text(done.Status.Message.Parts) != "done" {
		t.Errorf("last = %#v", done)
	}
}

func TestCancelReachesTheHarnessTask(t *testing.T) {
	h, url := startStepHarness(t)
	e := newExecutor(url, &bearers{})
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("go")), TaskID: "kt", ContextID: "kc"}
	stepped := make(chan struct{})
	finished := make(chan []a2a.Event)
	go func() {
		var out []a2a.Event
		for ev := range e.Execute(context.Background(), ec) {
			out = append(out, ev)
			if len(out) == 2 {
				close(stepped)
			}
		}
		finished <- out
	}()
	<-stepped
	cancel := collect(t, e.Cancel(context.Background(), ec))
	if cancel[0].(*a2a.TaskStatusUpdateEvent).Status.State != a2a.TaskStateCanceled {
		t.Errorf("cancel = %#v", cancel[0])
	}
	select {
	case id := <-h.canceled:
		if id == "" {
			t.Error("the harness was asked to cancel no task")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel never reached the harness's task")
	}
	select {
	case out := <-finished:
		if last, ok := out[len(out)-1].(*a2a.TaskStatusUpdateEvent); ok && last.Status.State == a2a.TaskStateCompleted {
			t.Errorf("a cancelled turn still completed: %#v", last)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled turn never ended")
	}
}

func TestModelProxySendsTheHoldsListToTheGuardiansRoot(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotPath = r.URL.RequestURI() }))
	defer upstream.Close()
	proxy, err := modelProxy(modelTarget{Root: upstream.URL + "/api/v1"}, &bearers{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()
	if _, err := http.Get(srv.URL + holdsPath + "?session=s-1"); err != nil {
		t.Fatal(err)
	}
	if gotPath != holdsPath+"?session=s-1" {
		t.Errorf("the guardian saw %q, want its own holds path", gotPath)
	}
}
