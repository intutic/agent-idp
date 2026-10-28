/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package conformance checks a live agent endpoint against the Agent Runtime Contract
// (docs/spec/agent-runtime-contract.md, M25). Each Check maps to one numbered requirement in
// that document, so a report line points straight at the rule it tests.
package conformance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Level is a requirement's RFC 2119 strength.
type Level string

const (
	Must   Level = "MUST"
	Should Level = "SHOULD"
)

// Result is one requirement's outcome against an endpoint.
type Result struct {
	ID     string // requirement id in the spec, e.g. "ARC-2"
	Level  Level
	Title  string
	Passed bool
	Detail string
}

// Report is every requirement's result for one endpoint.
type Report struct {
	Endpoint string
	Results  []Result
	// Versions are the A2A versions the endpoint was checked in, when not both.
	Versions []string
}

// Conformant reports whether every MUST requirement passed.
func (r Report) Conformant() bool {
	for _, res := range r.Results {
		if res.Level == Must && !res.Passed {
			return false
		}
	}
	return true
}

// String renders the report one requirement per line.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent Runtime Contract conformance: %s\n", r.Endpoint)
	for _, res := range r.Results {
		mark := "PASS"
		if !res.Passed {
			mark = "FAIL"
		}
		fmt.Fprintf(&b, "  %s %-6s %-6s %s", mark, res.ID, res.Level, res.Title)
		if res.Detail != "" {
			fmt.Fprintf(&b, " — %s", res.Detail)
		}
		b.WriteString("\n")
	}
	if len(r.Versions) > 0 {
		fmt.Fprintf(&b, "  (checked in A2A %s only: the platform translates the other version for it)\n", strings.Join(r.Versions, ", "))
	}
	verdict := "CONFORMANT"
	if !r.Conformant() {
		verdict = "NOT CONFORMANT"
	}
	fmt.Fprintf(&b, "  => %s\n", verdict)
	return b.String()
}

// Options tunes a run.
type Options struct {
	// ExpectedURL, when set, is the url the agent card must advertise (ARC-3): behind the
	// gateway, the agent's gateway endpoint.
	ExpectedURL string
	// Prompt is the text sent in the message/send probe.
	Prompt string
	// ModelLogURL is the request log of the model the harness calls (mockllm's
	// /debug/requests). Set, it enables ARC-11: the harness forwards the session header on its
	// model calls. Only a local run against the test double has one.
	ModelLogURL string
	// ToolEcho, when set, enables ARC-10: the harness is bound to a tool whose result starts
	// with ToolEcho (mock-mcp's "mock-mcp-echo", mock-utcp's "mock-utcp-echo"), and the model
	// (mockllm) calls it, so the reply must carry "mockllm-echo: <ToolEcho>: ".
	ToolEcho string
	// ForbiddenTools are tools the bound server offers but TOOL_<NAME>_TOOLS leaves out.
	// With ModelLogURL and ToolEcho set, they enable ARC-10b: the model is never offered them.
	ForbiddenTools []string
	// GRPCAddr, when set, is where ARC-13 dials the gRPC interface the card advertises (a
	// local run publishes the harness's port elsewhere than the card says).
	GRPCAddr string
	// A2AVersions, when set, are the A2A JSON-RPC versions the harness answers ("1.0", "0.3"),
	// as its HarnessClass declares them: a harness that answers one is checked in that one (its
	// v0.3 checks ARC-5, 6, 9, or its v1.0 checks ARC-12, 12b), since the platform translates
	// the other for it. Unset means both, as the contract asks.
	A2AVersions []string
	// Token, when set, is sent as the bearer on every request to the agent's endpoint: the
	// platform's gateway requires a caller's JWT (a projected service-account token for its
	// audience, agentgateway.inboundAuth).
	Token string
	// SlowPrompt, when set, is a prompt whose turn the model holds for a while (mockllm's
	// "mockllm-slow-<seconds>"), which enables ARC-15: a task cancelled mid-turn ends canceled.
	SlowPrompt string
	// LongPrompt and LongWithin, when set, enable ARC-16: a turn the model holds longer than the
	// CLI caps the contract used to allow completes within LongWithin.
	LongPrompt string
	LongWithin time.Duration
	// HeldPrompt and HeldWithin, when set, enable ARC-18: a turn whose model call is held the way
	// the platform's guardian holds one for approval (mockllm's "mockllm-held-<seconds>": a
	// streamed call kept alive with SSE comments, then answered) completes within HeldWithin.
	HeldPrompt string
	HeldWithin time.Duration
	// Restart, when set, restarts the harness (its workspace kept), which enables ARC-21: a task
	// that finished before the restart is still answered, completed, after it.
	Restart func(ctx context.Context) error
	// Refuse, when set with ModelLogURL and ToolEcho, enables ARC-22: the harness is bound to the
	// tool server's "reverse" tool as well as its echo tool, and Refuse puts in force a policy
	// refusing the tool under the name the harness offered it to the model (an intutic-proxy SOP
	// naming it in deny_tools). A harness that offers its tools through a catalog (a search tool
	// and a call tool, catalogs) calls the reverse tool through the catalog's call tool: then tool
	// is that call tool and arg the literal its arguments name the reverse tool by (an SOP's
	// hook_rule, argContains), else arg is "". A refused call does not run, and the echo tool
	// still does. A run with Refuse checks ARC-22 alone, after the card: its binding and its
	// policy are not what the other checks expect.
	Refuse func(ctx context.Context, tool, arg string) error
	// RefusedAtGate, with Refuse, checks ARC-23 in ARC-22's place: Refuse puts in force an SOP
	// Intutic's tool-call gates hold the tool under (review_before), and the harness, asking the
	// gate before the call, does not run it.
	RefusedAtGate bool
	// RefusedShell, with Refuse, checks ARC-24 in ARC-22's place: the harness's own shell tool
	// (a coding CLI's Bash, shell, run_shell_command, ...), which Refuse holds at the CLI's own
	// hook gate (an SOP's review_before naming it), is not run, and a bound tool still is.
	RefusedShell bool
}

// speaks reports whether the options' harness answers A2A version v.
func (o Options) speaks(v string) bool {
	return len(o.A2AVersions) == 0 || slices.Contains(o.A2AVersions, v)
}

// grpcCheck is ARC-13's check (grpc.go): nil in the single-file checker, which leaves the
// gRPC binding unchecked because it takes non-standard-library packages.
var grpcCheck func(ctx context.Context, addr, prompt string) error

// SessionHeader is the header the platform sets on every call to a harness, which the harness
// forwards on its model calls (the contract's §5).
const SessionHeader = "X-AgentIDP-Session"

// Run checks endpoint (the agent's base URL, ending in "/") against the contract.
func Run(ctx context.Context, c *http.Client, endpoint string, opts Options) Report {
	if !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	if opts.Token != "" {
		c = withBearer(c, endpoint, opts.Token)
	}
	if opts.Prompt == "" {
		opts.Prompt = "agent-runtime-contract conformance probe"
	}
	rep := Report{Endpoint: endpoint}
	if !opts.speaks("1.0") || !opts.speaks("0.3") {
		rep.Versions = opts.A2AVersions
	}
	add := func(id string, level Level, title string, err error) {
		res := Result{ID: id, Level: level, Title: title, Passed: err == nil}
		if err != nil {
			res.Detail = err.Error()
		}
		rep.Results = append(rep.Results, res)
	}

	card, err := getJSON(ctx, c, endpoint+".well-known/agent-card.json")
	add("ARC-1", Must, "GET /.well-known/agent-card.json returns a JSON object", err)
	add("ARC-2", Must, "agent card carries name, description, version, skills", requireFields(card, "name", "description", "version", "skills"))
	add("ARC-3", Must, "agent card advertises the URL clients should invoke", checkCardURL(card, opts.ExpectedURL))
	add("ARC-4", Should, "agent card declares protocolVersion and default input/output modes", checkModes(card))
	if opts.Refuse != nil {
		if opts.ModelLogURL != "" && opts.ToolEcho != "" {
			id, desc := refusalCheck(opts)
			add(id, Should, desc, checkRefusedTool(ctx, c, endpoint, opts, !opts.speaks("0.3")))
		}
		return rep
	}

	if opts.speaks("0.3") {
		reply, err := postJSON(ctx, c, endpoint, map[string]any{
			"jsonrpc": "2.0", "id": "arc-probe-1", "method": "message/send",
			"params": map[string]any{"message": map[string]any{
				"role": "user", "messageId": "arc-probe-1",
				"parts": []any{map[string]any{"kind": "text", "text": opts.Prompt}},
			}},
		})
		add("ARC-5", Must, "POST / message/send returns a JSON-RPC 2.0 result echoing the request id", checkResult(reply, err, "arc-probe-1"))
		add("ARC-6", Must, "the result is an A2A message or task carrying agent output", checkOutput(reply))
	}

	unknown, err := postJSON(ctx, c, endpoint, map[string]any{"jsonrpc": "2.0", "id": "arc-probe-2", "method": "arc/not-a-method"})
	add("ARC-7", Should, "an unknown method returns JSON-RPC error -32601", checkErrorCode(unknown, err, -32601))

	malformed, err := postRaw(ctx, c, endpoint, []byte(`{"jsonrpc":"2.0",`))
	add("ARC-8", Should, "a malformed request returns JSON-RPC error -32700", checkErrorCode(malformed, err, -32700))

	if opts.speaks("0.3") {
		add("ARC-9", Should, "POST / message/stream answers text/event-stream with JSON-RPC events ending in a final one",
			checkStream(ctx, c, endpoint, opts.Prompt))
	}

	if opts.speaks("1.0") {
		v1, err := postJSON(ctx, c, endpoint, v1Request("arc-probe-12", "SendMessage", opts.Prompt))
		add("ARC-12", Must, "POST / SendMessage (A2A v1.0) returns a message or task carrying agent output", checkV1Send(v1, err, "arc-probe-12"))
		streamLevel := Should
		if cardStreams(card) {
			streamLevel = Must
		}
		add("ARC-12b", streamLevel, "POST / SendStreamingMessage (A2A v1.0) answers text/event-stream ending in a message or a turn-ending status",
			checkV1Stream(ctx, c, endpoint, opts.Prompt))
	}
	if addr := cardGRPCAddress(card); addr != "" && grpcCheck != nil {
		if opts.GRPCAddr != "" {
			addr = opts.GRPCAddr
		}
		add("ARC-13", Should, "the A2A v1.0 gRPC interface the card lists answers SendMessage", grpcCheck(ctx, addr, opts.Prompt))
	}

	tasks := taskProbe{c: c, endpoint: endpoint, v1: !opts.speaks("0.3")}
	taskID, err := checkAsyncTask(ctx, tasks, opts.Prompt)
	add("ARC-14", Must, "a send that asks not to wait answers a task, which tasks/get then reports completed with the agent's output", err)
	add("ARC-14b", Should, "a second turn in the same conversation completes", checkSecondTurn(ctx, tasks, opts.Prompt))
	add("ARC-17", Must, "resubscribing to a task streams it and ends with its final status",
		checkResubscribe(ctx, c, endpoint, tasks.v1, taskID))
	if opts.SlowPrompt != "" {
		add("ARC-15", Must, "a task cancelled while its turn runs ends canceled", checkCancel(ctx, tasks, opts.SlowPrompt))
	}
	if opts.Restart != nil {
		durable, turn := restartHarness(ctx, c, endpoint, opts.Restart), error(nil)
		if durable == nil {
			durable, turn = checkDurableTask(ctx, tasks, taskID), checkTurnAfterRestart(ctx, tasks, opts.Prompt)
		} else {
			turn = durable
		}
		add("ARC-21", Should, "a task that finished before a restart is answered after it, from the workspace", durable)
		add("ARC-21b", Should, "after a restart, a new turn in the same conversation completes", turn)
	}
	if opts.LongPrompt != "" && opts.LongWithin > 0 {
		add("ARC-16", Must, "a turn longer than ten minutes completes", checkLongTurn(ctx, tasks, "arc-probe-16", opts.LongPrompt, opts.LongWithin))
	}
	if opts.HeldPrompt != "" && opts.HeldWithin > 0 {
		add("ARC-18", Must, "a turn whose model call is held for approval, and kept alive, completes",
			checkLongTurn(ctx, tasks, "arc-probe-18", opts.HeldPrompt, opts.HeldWithin))
	}

	if opts.ModelLogURL != "" {
		session := fmt.Sprintf("arc-11-%d", time.Now().UnixNano())
		_, err := sendAs(ctx, c, endpoint, session, "arc-probe-11", opts.Prompt, !opts.speaks("0.3"))
		if err == nil {
			err = requireModelCalls(ctx, c, opts.ModelLogURL, session, nil)
		}
		add("ARC-11", Must, "model calls carry the x-agentidp-session header the harness was called with", err)
	}
	if opts.ToolEcho != "" {
		session := fmt.Sprintf("arc-10-%d", time.Now().UnixNano())
		reply, err := sendAs(ctx, c, endpoint, session, "arc-probe-10", "tool check "+session, !opts.speaks("0.3"))
		if err == nil {
			err = checkToolEcho(agentText(reply), opts.ToolEcho)
		}
		add("ARC-10", Must, "the harness calls a bound tool when its model asks, and answers with the result", err)
		if opts.ModelLogURL != "" && len(opts.ForbiddenTools) > 0 {
			add("ARC-10b", Should, "the model is offered only the tools TOOL_<NAME>_TOOLS allows",
				requireModelCalls(ctx, c, opts.ModelLogURL, session, opts.ForbiddenTools))
		}
	}
	return rep
}

// refusalProbe is ARC-22's prompt: mockllm answers it with a call to the offered reverse tool,
// whose result (the prompt reversed) shows the call ran. shellProbe is ARC-24's: mockllm calls the
// harness's own shell tool to echo shellRan, whose output shows the call ran.
// refusalTurnTimeout bounds each refusal probe's turn, a new conversation's first.
const refusalTurnTimeout = 5 * time.Minute

const (
	refusalProbe = "agent-runtime-contract refusal probe mockllm-call-reverse"
	shellProbe   = "agent-runtime-contract shell probe mockllm-call-shell"
	shellRan     = "mockllm-shell-ran"
)

// refusalCheck is the check a run with Refuse makes: ARC-22, or, refused at the gate, ARC-23, or
// the harness's own shell tool held at its hook gate, ARC-24.
func refusalCheck(opts Options) (id, description string) {
	if opts.RefusedShell {
		return "ARC-24", "a call to the harness's own shell tool its hook gate holds does not run, and other tools still do"
	}
	if opts.RefusedAtGate {
		return "ARC-23", "a tool call Intutic's tool-call gate holds does not run, and other tools still do"
	}
	return "ARC-22", "a tool call the platform's policy refuses does not run, and other tools still do"
}

// checkRefusedTool is ARC-22 (or, refused at the gate, ARC-23): a turn calling the reverse tool
// runs it (so the binding works), then, with the policy refusing that tool by the name the model
// was offered, the same turn completes without running it, and a turn calling the echo tool still
// answers from its result.
func checkRefusedTool(ctx context.Context, c *http.Client, endpoint string, opts Options, v1 bool) error {
	probe, ran, find := refusalProbe, reversed(refusalProbe), func(t string) bool { return strings.Contains(strings.ToLower(t), "reverse") }
	id := "22"
	switch {
	case opts.RefusedShell:
		probe, ran, find, id = shellProbe, shellRan, isShellTool, "24"
	case opts.RefusedAtGate:
		id = "23"
	}
	// Each probe is a conversation of its own, which a harness may start a server for (OpenClaw
	// its gateway, close to a minute on a CI runner): its turns get longer than one request.
	turns := *c
	turns.Timeout = max(c.Timeout, refusalTurnTimeout)
	c = &turns
	session := fmt.Sprintf("arc-%s-%d", id, time.Now().UnixNano())
	reply, err := sendIn(ctx, c, endpoint, session, session, "arc-probe-"+id+"a", probe, v1)
	if err != nil {
		return err
	}
	tool, err := offeredTool(ctx, c, opts.ModelLogURL, session, find)
	arg := ""
	if err != nil && !opts.RefusedShell {
		// A catalog's tools are not offered: the reverse tool is called through the catalog.
		if tool, err = offeredTool(ctx, c, opts.ModelLogURL, session, isCatalogCall); err == nil {
			arg = "reverse"
		}
	}
	if err != nil {
		return err
	}
	if !strings.Contains(agentText(reply), ran) {
		return fmt.Errorf("before any policy, the turn did not run the tool %q: reply %.160q", tool, agentText(reply))
	}
	if err := opts.Refuse(ctx, tool, arg); err != nil {
		return fmt.Errorf("putting a policy refusing %q in force: %w", tool, err)
	}
	reply, err = sendIn(ctx, c, endpoint, session+"-refused", session+"-refused", "arc-probe-"+id+"b", probe, v1)
	if err != nil {
		return fmt.Errorf("the turn whose tool call the policy refuses: %w", err)
	}
	if text := agentText(reply); strings.Contains(text, ran) {
		return fmt.Errorf("the refused tool %q ran: reply %.160q", tool, text)
	} else if strings.TrimSpace(text) == "" {
		return fmt.Errorf("the turn whose tool call the policy refuses answered no text")
	}
	reply, err = sendIn(ctx, c, endpoint, session+"-echo", session+"-echo", "arc-probe-"+id+"c", "tool check "+session, v1)
	if err != nil {
		return fmt.Errorf("the echo turn under the policy: %w", err)
	}
	return checkToolEcho(agentText(reply), opts.ToolEcho)
}

// catalogCalls are the tools through which a harness calls the tools it defers behind a catalog
// rather than offering them: Grok Build's use_tool, eve's eve__tool, Antigravity's call_mcp_tool.
var catalogCalls = []string{"use_tool", "eve__tool", "call_mcp_tool"}

func isCatalogCall(name string) bool { return slices.Contains(catalogCalls, name) }

// isShellTool reports whether a tool's name says it runs shell commands, as mockllm's shell marker
// picks it (images/mockllm): never a bound MCP tool.
func isShellTool(name string) bool {
	n := strings.ToLower(name)
	if i := strings.LastIndexAny(n, "/_."); i >= 0 && strings.Contains(n[:i], "mcp") {
		return false
	}
	return strings.Contains(n, "bash") || strings.Contains(n, "shell") || n == "terminal" || n == "exec" ||
		strings.HasSuffix(n, "exec_command") || strings.HasSuffix(n, "execute_command") || strings.HasSuffix(n, "run_command") ||
		strings.HasSuffix(n, "run_commands") || strings.HasSuffix(n, "terminal_command")
}

// offeredTool names the tool on session's calls that match takes: the one the model called, where
// the log says, else the first offered, as a call names it: mockllm logs a Responses namespace's function as "<namespace>/<name>" (Codex
// offers each MCP server as one), and a call names the function, its namespace beside it.
func offeredTool(ctx context.Context, c *http.Client, logURL, session string, match func(string) bool) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL+"?session="+session, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("reading the model's request log: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var calls []struct {
		Tools  []string `json:"tools"`
		Called string   `json:"called"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&calls); err != nil {
		return "", fmt.Errorf("decoding the model's request log: %w", err)
	}
	// The tool the model called, where mockllm logs it: of several that match (OpenClaw's terminal
	// and exec), the one the probe reached.
	for _, call := range calls {
		if call.Called != "" && match(call.Called) {
			return call.Called[strings.LastIndex(call.Called, "/")+1:], nil
		}
	}
	for _, call := range calls {
		for _, t := range call.Tools {
			if match(t) {
				return t[strings.LastIndex(t, "/")+1:], nil
			}
		}
	}
	return "", fmt.Errorf("no model call on session %s was offered the tool to check (mock-mcp's reverse, or the harness's own shell)", session)
}

// reversed is s with its runes in reverse order, as mock-mcp's reverse tool answers.
func reversed(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

// checkToolEcho requires the reply to be the model's answer (mockllm's "mockllm-echo: ") made
// from the tool's result ("<toolEcho>: ..."): the result appears after the model's prefix. How a
// framework frames a result for its model in between (OpenHands prefixes "[Tool 'echo'
// executed.]") is its own business.
func checkToolEcho(text, toolEcho string) error {
	model := strings.Index(text, "mockllm-echo: ")
	tool := strings.LastIndex(text, toolEcho+": ")
	if model < 0 || tool < model {
		return fmt.Errorf("reply %.160q is not the model's answer from the tool's result (%q after \"mockllm-echo: \"): "+
			"the model's tool call was not made or not answered", text, toolEcho+": ")
	}
	return nil
}

// sendAs sends message/send carrying text, as a call the platform made for session.
func sendAs(ctx context.Context, c *http.Client, endpoint, session, id, text string, v1 bool) (map[string]any, error) {
	return sendIn(ctx, c, endpoint, session, "", id, text, v1)
}

// sendIn is sendAs in a conversation of its own, contextID (none when ""): a harness that keeps
// one conversation per contextId (Antigravity) carries one probe's tool calls into the next
// otherwise, and a policy refusing a call refuses every request whose history holds it.
func sendIn(ctx context.Context, c *http.Client, endpoint, session, contextID, id, text string, v1 bool) (map[string]any, error) {
	body := map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "message/send",
		"params": map[string]any{"message": map[string]any{
			"role": "user", "messageId": id, "parts": []any{map[string]any{"kind": "text", "text": text}},
		}},
	}
	if v1 {
		body = v1Request(id, "SendMessage", text)
	}
	if contextID != "" {
		body["params"].(map[string]any)["message"].(map[string]any)["contextId"] = contextID
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SessionHeader, session)
	reply, err := do(c, req)
	if err == nil {
		err = checkResult(reply, nil, id)
	}
	return reply, err
}

// requireModelCalls reads the model's request log for session and requires at least one call,
// none of which was offered a tool whose name contains one of forbidden.
func requireModelCalls(ctx context.Context, c *http.Client, logURL, session string, forbidden []string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL+"?session="+session, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("reading the model's request log: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var calls []struct {
		Tools []string `json:"tools"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&calls); err != nil {
		return fmt.Errorf("decoding the model's request log: %w", err)
	}
	if len(calls) == 0 {
		return fmt.Errorf("no model call carried %s: %s", SessionHeader, session)
	}
	for _, call := range calls {
		for _, t := range call.Tools {
			for _, f := range forbidden {
				if strings.Contains(t, f) {
					return fmt.Errorf("the model was offered %q, which TOOL_<NAME>_TOOLS leaves out", t)
				}
			}
		}
	}
	return nil
}

// agentText concatenates the agent text a message/send result carries: a message's parts, or a
// task's artifacts and agent history.
func agentText(reply map[string]any) string {
	result, _ := reply["result"].(map[string]any)
	// A v1.0 result wraps its message or task.
	if inner, ok := result["message"].(map[string]any); ok {
		result = inner
	} else if inner, ok := result["task"].(map[string]any); ok {
		result = inner
	}
	var b strings.Builder
	collect := func(parts any) {
		list, _ := parts.([]any)
		for _, p := range list {
			if pm, ok := p.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
	}
	collect(result["parts"])
	for _, key := range []string{"artifacts", "history"} {
		list, _ := result[key].([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok && (key == "artifacts" || m["role"] == "agent" || m["role"] == "ROLE_AGENT") {
				collect(m["parts"])
			}
		}
	}
	return b.String()
}

// checkStream sends message/stream and requires an SSE reply: each `data:` line a JSON-RPC 2.0
// response echoing the request id with a result, at least one result carrying agent text, and
// the last a final status update or a message.
func checkStream(ctx context.Context, c *http.Client, endpoint, prompt string) error {
	events, err := streamResults(ctx, c, endpoint, map[string]any{
		"jsonrpc": "2.0", "id": "arc-probe-9", "method": "message/stream",
		"params": map[string]any{"message": map[string]any{
			"role": "user", "messageId": "arc-probe-9",
			"parts": []any{map[string]any{"kind": "text", "text": prompt}},
		}},
	}, "arc-probe-9")
	if err != nil {
		return err
	}
	last := events[len(events)-1]
	kind, _ := last["kind"].(string)
	if final, _ := last["final"].(bool); kind != "message" && (kind != "status-update" || !final) {
		return fmt.Errorf("last event must be a final status-update or a message, got kind=%q final=%v", kind, last["final"])
	}
	if slices.ContainsFunc(events, hasAgentText) {
		return nil
	}
	return errors.New("no event carried agent text")
}

// readSSEResults reads a server-sent-events reply: each `data:` line a JSON-RPC 2.0 response
// echoing id with a result object, which is returned in order.
func readSSEResults(resp *http.Response, id string) ([]map[string]any, error) {
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("content-type %q, want text/event-stream (status %d, body %.200s)", ct, resp.StatusCode, raw)
	}
	var events []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &frame); err != nil {
			return nil, fmt.Errorf("event is not JSON: %w", err)
		}
		if frame["id"] != id {
			return nil, fmt.Errorf("event id %v does not echo the request id", frame["id"])
		}
		if e, has := frame["error"]; has {
			return nil, fmt.Errorf("stream carried a JSON-RPC error: %v", e)
		}
		result, _ := frame["result"].(map[string]any)
		if result == nil {
			return nil, errors.New("event without a result object")
		}
		events = append(events, result)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, errors.New("no events received")
	}
	return events, nil
}

// hasAgentText reports whether an event (message, task, status-update or artifact-update) carries
// at least one non-empty text part.
func hasAgentText(ev map[string]any) bool {
	partsOf := func(m map[string]any) bool {
		parts, _ := m["parts"].([]any)
		return slices.ContainsFunc(parts, func(p any) bool {
			pm, _ := p.(map[string]any)
			t, _ := pm["text"].(string)
			return strings.TrimSpace(t) != ""
		})
	}
	if partsOf(ev) {
		return true
	}
	if art, _ := ev["artifact"].(map[string]any); art != nil && partsOf(art) {
		return true
	}
	if arts, _ := ev["artifacts"].([]any); slices.ContainsFunc(arts, func(a any) bool {
		am, _ := a.(map[string]any)
		return am != nil && partsOf(am)
	}) {
		return true
	}
	if st, _ := ev["status"].(map[string]any); st != nil {
		if msg, _ := st["message"].(map[string]any); msg != nil && partsOf(msg) {
			return true
		}
	}
	return false
}

func getJSON(ctx context.Context, c *http.Client, url string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return do(c, req)
}

func postJSON(ctx context.Context, c *http.Client, url string, body any) (map[string]any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return postRaw(ctx, c, url, raw)
}

func postRaw(ctx context.Context, c *http.Client, url string, raw []byte) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return do(c, req)
}

// do returns the decoded JSON object body. Non-2xx responses still decode when they carry a
// JSON body: JSON-RPC errors may legitimately arrive with a 4xx status.
func do(c *http.Client, req *http.Request) (map[string]any, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("HTTP %d, body is not a JSON object: %.120q", resp.StatusCode, body)
	}
	return obj, nil
}

func requireFields(obj map[string]any, fields ...string) error {
	if obj == nil {
		return fmt.Errorf("no agent card")
	}
	var missing []string
	for _, f := range fields {
		if _, ok := obj[f]; !ok {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// cardInterfaces returns the card's advertised (url, protocolVersion) pairs in either A2A
// shape: v0.3's top-level url/protocolVersion, or v1.0's supportedInterfaces[] entries.
func cardInterfaces(card map[string]any) [][2]string {
	var out [][2]string
	if url, _ := card["url"].(string); url != "" {
		version, _ := card["protocolVersion"].(string)
		out = append(out, [2]string{url, version})
	}
	interfaces, _ := card["supportedInterfaces"].([]any)
	for _, i := range interfaces {
		if m, ok := i.(map[string]any); ok {
			url, _ := m["url"].(string)
			version, _ := m["protocolVersion"].(string)
			if url != "" {
				out = append(out, [2]string{url, version})
			}
		}
	}
	return out
}

func checkCardURL(card map[string]any, expected string) error {
	if card == nil {
		return fmt.Errorf("no agent card")
	}
	interfaces := cardInterfaces(card)
	if len(interfaces) == 0 {
		return fmt.Errorf("card has no url (neither top-level nor in supportedInterfaces)")
	}
	if expected == "" {
		return nil
	}
	var seen []string
	for _, i := range interfaces {
		if i[0] == expected {
			return nil
		}
		seen = append(seen, i[0])
	}
	return fmt.Errorf("card advertises %v, want %q", seen, expected)
}

func checkModes(card map[string]any) error {
	if err := requireFields(card, "defaultInputModes", "defaultOutputModes"); err != nil {
		return err
	}
	if v, _ := card["protocolVersion"].(string); v != "" {
		return nil
	}
	for _, i := range cardInterfaces(card) {
		if i[1] != "" {
			return nil
		}
	}
	return fmt.Errorf("no protocolVersion (neither top-level nor in supportedInterfaces)")
}

func checkResult(reply map[string]any, err error, id string) error {
	if err != nil {
		return err
	}
	if reply["jsonrpc"] != "2.0" {
		return fmt.Errorf("jsonrpc = %v", reply["jsonrpc"])
	}
	if reply["id"] != id {
		return fmt.Errorf("id = %v, want %q", reply["id"], id)
	}
	if e, ok := reply["error"]; ok {
		return fmt.Errorf("error response: %v", e)
	}
	if _, ok := reply["result"].(map[string]any); !ok {
		return fmt.Errorf("no result object")
	}
	return nil
}

// checkOutput accepts either result shape A2A allows for message/send: a Message (kind
// "message", agent parts) or a Task (kind "task", whose artifacts or history carry agent
// output). Agent-authored text must be present somewhere.
func checkOutput(reply map[string]any) error {
	result, ok := reply["result"].(map[string]any)
	if !ok {
		return fmt.Errorf("no result object")
	}
	switch result["kind"] {
	case "message":
		if result["role"] != "agent" || !hasText(result["parts"]) {
			return fmt.Errorf("message result has no agent text part")
		}
		return nil
	case "task":
		if artifacts, ok := result["artifacts"].([]any); ok {
			for _, a := range artifacts {
				if am, ok := a.(map[string]any); ok && hasText(am["parts"]) {
					return nil
				}
			}
		}
		if history, ok := result["history"].([]any); ok {
			for _, h := range history {
				if hm, ok := h.(map[string]any); ok && hm["role"] == "agent" && hasText(hm["parts"]) {
					return nil
				}
			}
		}
		return fmt.Errorf("task result carries no agent text")
	default:
		return fmt.Errorf("result kind %v is neither message nor task", result["kind"])
	}
}

func hasText(parts any) bool {
	list, _ := parts.([]any)
	for _, p := range list {
		if pm, ok := p.(map[string]any); ok && pm["kind"] == "text" && pm["text"] != "" {
			return true
		}
	}
	return false
}

func checkErrorCode(reply map[string]any, err error, want int) error {
	if err != nil {
		return err
	}
	e, ok := reply["error"].(map[string]any)
	if !ok {
		return fmt.Errorf("no JSON-RPC error object")
	}
	if code, _ := e["code"].(float64); int(code) != want {
		return fmt.Errorf("error code %v, want %d", e["code"], want)
	}
	return nil
}

// withBearer is c sending token as the bearer on requests under endpoint only (never to the
// model's request log, which is another server).
func withBearer(c *http.Client, endpoint, token string) *http.Client {
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	out := *c
	out.Transport = bearerTransport{base: base, prefix: endpoint, token: token}
	return &out
}

type bearerTransport struct {
	base          http.RoundTripper
	prefix, token string
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasPrefix(req.URL.String(), t.prefix) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.base.RoundTrip(req)
}
