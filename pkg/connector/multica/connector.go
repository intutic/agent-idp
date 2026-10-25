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

package multica

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/intutic/agent-idp/pkg/connector"
)

// Version is what the connector registers as its version.
const Version = "0.1.0"

// RuntimeType is the runtime type it registers ("provider" in Multica's answer).
const RuntimeType = "agentidp"

// Runtime is one runtime and the agent that serves it.
type Runtime struct {
	Name string `json:"name"`
	// Agent is the ManagedAgent's name; Endpoint its gateway address; Model the model its usage
	// is reported under.
	Agent    string `json:"agent"`
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
}

// Turns runs turns of agents (pkg/connector's Turns).
type Turns interface {
	Start(ctx context.Context, endpoint, contextID, text string, data map[string]any) (Turn, error)
}

// Turn is a running turn.
type Turn interface {
	Follow(ctx context.Context, onStep func(connector.Step), onText func(string)) (connector.Result, error)
	Cancel(ctx context.Context) error
}

// SessionTokens reads a conversation's cumulative tokens.
type SessionTokens func(ctx context.Context, agent, contextID string) (in, out int64, err error)

// Reporter is told what the connector does (pkg/connector's Status).
type Reporter interface {
	Registered(ctx context.Context, runtimes []RegisteredRuntime, err error)
	Heartbeat(ctx context.Context)
	Active(ctx context.Context, n int)
}

// Connector serves runtimes to a Multica server.
type Connector struct {
	API   *Client
	Turns Turns
	Usage SessionTokens
	Out   Reporter
	Log   *slog.Logger

	DaemonID    string
	WorkspaceID string
	DeviceName  string
	Runtimes    []Runtime
	Concurrency int
	// AllowRemoteMCP hands a task's remote MCP servers (its agent's mcp_config) to its turn.
	AllowRemoteMCP bool

	// Intervals (defaults in parentheses): Poll, the claim poll (5 s); Heartbeat (15 s); Status,
	// the cancel poll of a running task (5 s); Flush, how often answer text is sent (2 s);
	// UsageSettle, how long the session's usage must hold still before it is reported (70 s:
	// longer than one metering rollup); UsageWait, how long to wait for it at all (5 min); Grace,
	// how long a stopping connector gives its tasks to report (20 s).
	Poll, Heartbeat, Status, Flush, UsageSettle, UsageWait, Grace time.Duration

	ids    map[string]Runtime // runtime id → runtime
	active sync.WaitGroup
	slots  chan struct{}
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Run registers the runtimes and serves their tasks until ctx ends; then it stops the turns it
// runs and reports their tasks failed.
func (c *Connector) Run(ctx context.Context) error {
	if c.Concurrency <= 0 {
		c.Concurrency = 1
	}
	c.slots = make(chan struct{}, c.Concurrency)
	if err := c.register(ctx); err != nil {
		return err
	}
	ids := make([]string, 0, len(c.ids))
	for id := range c.ids {
		ids = append(ids, id)
	}

	work, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	go c.heartbeats(ctx, ids)
	// The server's wake claims at once; the poll catches anything a dropped connection missed.
	wake := make(chan struct{}, 1)
	go c.API.Wake(ctx, ids, func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	poll := time.NewTicker(or(c.Poll, 5*time.Second))
	defer poll.Stop()
	for {
		c.claim(ctx, work, ids)
		select {
		case <-wake:
			continue
		case <-ctx.Done():
			c.Log.Info("stopping: ending the running tasks")
			stop()
			done := make(chan struct{})
			go func() { c.active.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(or(c.Grace, 20*time.Second)):
				c.Log.Warn("stopped before every task reported")
			}
			return nil
		case <-poll.C:
		}
	}
}

func (c *Connector) register(ctx context.Context) error {
	specs := make([]RuntimeSpec, 0, len(c.Runtimes))
	for _, r := range c.Runtimes {
		specs = append(specs, RuntimeSpec{Name: r.Name, Type: RuntimeType, Version: Version, Status: "online"})
	}
	req := RegisterRequest{WorkspaceID: c.WorkspaceID, DaemonID: c.DaemonID, DeviceName: c.DeviceName,
		CLIVersion: "agentidp-connector " + Version, LegacyDaemonIDs: []string{}, Runtimes: specs}
	wait := time.Second
	for {
		got, err := c.API.Register(ctx, req)
		if err == nil && len(got) != len(c.Runtimes) {
			err = fmt.Errorf("registered %d runtimes of %d", len(got), len(c.Runtimes))
		}
		if err == nil {
			c.ids = map[string]Runtime{}
			for i, g := range got {
				c.ids[g.ID] = c.Runtimes[i]
			}
			c.Out.Registered(ctx, got, nil)
			c.Log.Info("registered", "runtimes", len(got))
			return nil
		}
		c.Out.Registered(ctx, nil, err)
		c.Log.Warn("registering", "err", err, "retryIn", wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

func (c *Connector) heartbeats(ctx context.Context, ids []string) {
	t := time.NewTicker(or(c.Heartbeat, 15*time.Second))
	defer t.Stop()
	for {
		ok := true
		for _, id := range ids {
			if err := c.API.Heartbeat(ctx, id); err != nil {
				ok = false
				if ctx.Err() == nil {
					c.Log.Warn("heartbeat", "runtime", id, "err", err)
				}
			}
		}
		if ok {
			c.Out.Heartbeat(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// claim claims as many tasks as there are free slots and starts them under work.
func (c *Connector) claim(ctx, work context.Context, ids []string) {
	free := cap(c.slots) - len(c.slots)
	if free == 0 || ctx.Err() != nil {
		return
	}
	tasks, err := c.API.Claim(ctx, c.DaemonID, free, ids)
	if err != nil {
		if ctx.Err() == nil {
			c.Log.Warn("claiming", "err", err)
		}
		return
	}
	report := context.WithoutCancel(ctx)
	for i := range tasks {
		t := tasks[i]
		rt, ok := c.ids[t.RuntimeID]
		if !ok {
			c.Log.Warn("claimed a task of a runtime this connector did not register", "task", t.ID, "runtime", t.RuntimeID)
			continue
		}
		c.slots <- struct{}{}
		c.active.Add(1)
		c.Out.Active(report, len(c.slots))
		go func() {
			defer c.active.Done()
			usage := c.run(work, &t, rt)
			<-c.slots
			c.Out.Active(report, len(c.slots))
			if usage != nil {
				usage()
			}
		}()
	}
}

// ContextID is the platform conversation a Multica issue's tasks run in: one per issue, so a
// task that follows another on the same issue continues its conversation (and, with a
// session-scoped agent, its sandbox).
func ContextID(issueID string) string { return "multica-" + issueID }

// Prompt is the turn a task sends: the Multica agent's instructions, then the issue.
func Prompt(t *Task, is *Issue) string {
	var b strings.Builder
	if s := strings.TrimSpace(t.Agent.Instructions); s != "" {
		b.WriteString(s)
		b.WriteString("\n\n")
	}
	id, title := is.Identifier, is.Title
	if id == "" {
		id = t.IssueIdentifier
	}
	if title == "" {
		title = t.ThreadName
	}
	fmt.Fprintf(&b, "Issue %s: %s\n", id, title)
	if s := strings.TrimSpace(is.Description); s != "" {
		b.WriteString("\n")
		b.WriteString(s)
		b.WriteString("\n")
	}
	if t.Kind == "comment" && strings.TrimSpace(t.TriggerCommentContent) != "" {
		author := t.TriggerAuthorName
		if author == "" {
			author = "someone"
		}
		fmt.Fprintf(&b, "\nA new comment on the issue, from %s:\n%s\n", author, strings.TrimSpace(t.TriggerCommentContent))
	}
	if skills := skillFiles(t.Agent.Skills); len(skills) > 0 {
		b.WriteString("\nYour skills are in your workspace under .skills/ (read a skill's SKILL.md when it applies):\n")
		for _, sk := range t.Agent.Skills {
			if name := skillDir(sk.Name); name != "" {
				fmt.Fprintf(&b, "- %s: %s\n", name, skillDescription(sk.Content))
			}
		}
	}
	if len(t.Repos) > 0 {
		b.WriteString("\nThe workspace's repositories (cloned under repos/ in your workspace where the platform can reach them):\n")
		for _, r := range t.Repos {
			if r.Description != "" {
				fmt.Fprintf(&b, "- %s (%s)\n", r.URL, r.Description)
			} else {
				fmt.Fprintf(&b, "- %s\n", r.URL)
			}
		}
	}
	return b.String()
}

// TaskKey is the data part a task's turn carries for its harness (Agent Runtime Contract 0.3,
// §3a): files to write into the workspace, repositories to clone into it, environment variables
// for the turn's processes, and MCP servers for its tools.
const TaskKey = "agentidp.task"

// TaskData is t's data part for its turn: the agent's skills as files under .skills/, the
// workspace's repositories, the agent's environment, and, when the connector allows remote MCP,
// the agent's remote MCP servers.
func TaskData(t *Task, allowRemoteMCP bool) map[string]any {
	data := map[string]any{}
	if files := skillFiles(t.Agent.Skills); len(files) > 0 {
		data["files"] = files
	}
	if len(t.Repos) > 0 {
		repos := make([]any, 0, len(t.Repos))
		for _, r := range t.Repos {
			repos = append(repos, map[string]any{"url": r.URL})
		}
		data["repos"] = repos
	}
	if len(t.Agent.CustomEnv) > 0 {
		env := map[string]any{}
		for k, v := range t.Agent.CustomEnv {
			env[k] = v
		}
		data["env"] = env
	}
	if allowRemoteMCP && t.Agent.MCPConfig != nil {
		var tools []any
		for _, name := range sortedKeys(t.Agent.MCPConfig.Servers) {
			srv := t.Agent.MCPConfig.Servers[name]
			if (srv.Type != "http" && srv.Type != "streamable-http" && srv.Type != "") || !strings.HasPrefix(srv.URL, "http") {
				continue // a local (stdio) server runs nowhere here
			}
			headers := map[string]any{}
			for k, v := range srv.Headers {
				headers[k] = v
			}
			tools = append(tools, map[string]any{"name": name, "url": srv.URL, "headers": headers})
		}
		if len(tools) > 0 {
			data["tools"] = tools
		}
	}
	if len(data) == 0 {
		return nil
	}
	return map[string]any{TaskKey: data}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// skillDir is a skill's directory name under .skills/: its name, kept to safe characters.
func skillDir(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), ".-")
}

// skillFiles are the skills' files: each SKILL.md and its supporting files, under .skills/<name>/
// (a path that leaves the skill is dropped).
func skillFiles(skills []Skill) []any {
	var out []any
	for _, sk := range skills {
		dir := skillDir(sk.Name)
		if dir == "" || sk.Content == "" {
			continue
		}
		out = append(out, map[string]any{"path": ".skills/" + dir + "/SKILL.md", "content": sk.Content})
		for _, f := range sk.Files {
			clean := path.Clean("/" + f.Path)
			if f.Path == "" || strings.Contains(f.Path, "..") || clean == "/" {
				continue
			}
			out = append(out, map[string]any{"path": ".skills/" + dir + clean, "content": f.Content})
		}
	}
	return out
}

// skillDescription is a SKILL.md's front-matter description, or its first line.
func skillDescription(content string) string {
	for line := range strings.SplitSeq(content, "\n") {
		if d, ok := strings.CutPrefix(strings.TrimSpace(line), "description:"); ok {
			d = strings.Trim(strings.TrimSpace(d), `"'`)
			if len(d) > 160 {
				d = d[:160] + "…"
			}
			return d
		}
	}
	return "see its SKILL.md"
}

// workDir is the session's working directory the connector reports: the harness's workspace
// (Agent Runtime Contract, AGENTIDP_WORKSPACE).
const workDir = "/workspace"

const summaryLimit = 200

// stoppedMessage is a task's failure when the connector stopped while it ran.
const stoppedMessage = "the platform's connector stopped while the task ran"

func summary(s connector.Step) string {
	label := map[string]string{"thinking": "Thinking", "tool-use": "Calling", "tool-result": "Tool result",
		"status": "Status", "log": "Log"}[s.Kind]
	if label == "" {
		label = s.Kind
	}
	text := strings.Join(strings.Fields(s.Text), " ")
	if len(text) > summaryLimit {
		text = text[:summaryLimit] + "…"
	}
	if text == "" {
		return label
	}
	return label + ": " + text
}

// run runs one claimed task to its end at Multica, and answers the usage report to make once
// the session's metering settles (nil for none).
func (c *Connector) run(ctx context.Context, t *Task, rt Runtime) func() {
	log := c.Log.With("task", t.ID, "issue", t.IssueIdentifier, "agent", rt.Agent)
	// Reports outlive a stopping connector's ctx: a task it ends is reported as such.
	report := context.WithoutCancel(ctx)
	ctxID := ContextID(t.IssueID)
	fail := func(msg string) {
		log.Info("task failed", "reason", msg)
		if err := c.API.Fail(report, t.ID, msg, ctxID, workDir); err != nil {
			log.Warn("reporting the failure", "err", err)
		}
	}
	if err := c.API.Start(report, t); err != nil {
		log.Warn("starting the task", "err", err)
		return nil
	}
	issue, err := c.API.ReadIssue(report, t)
	if err != nil {
		fail("reading the issue: " + err.Error())
		return nil
	}
	in0, out0, err := c.Usage(report, rt.Agent, ctxID)
	if err != nil {
		log.Warn("reading the session's usage", "err", err)
	}
	if err := c.API.Session(report, t.ID, ctxID, workDir); err != nil {
		log.Warn("reporting the session", "err", err)
	}
	turn, err := c.Turns.Start(ctx, rt.Endpoint, ctxID, Prompt(t, issue), TaskData(t, c.AllowRemoteMCP))
	if err != nil {
		if ctx.Err() != nil {
			// Stopped while the send waited (a cold sandbox, say): no turn ever started.
			fail(stoppedMessage)
		} else {
			fail(err.Error())
		}
		return nil
	}
	log.Info("task running", "a2aTask", turnID(turn))

	follow, stopFollow := context.WithCancel(ctx)
	defer stopFollow()
	var cancelled bool
	var mu sync.Mutex
	go func() { // the cancel watch
		tick := time.NewTicker(or(c.Status, 5*time.Second))
		defer tick.Stop()
		for {
			select {
			case <-follow.Done():
				return
			case <-tick.C:
			}
			st, err := c.API.Status(report, t.ID)
			if err != nil || st != "cancelled" {
				continue
			}
			mu.Lock()
			cancelled = true
			mu.Unlock()
			if err := turn.Cancel(report); err != nil {
				log.Warn("cancelling the turn", "err", err)
			}
			stopFollow()
			return
		}
	}()

	msgs := newMessages(c, report, t.ID, or(c.Flush, 2*time.Second), log)
	step := 0
	res, err := turn.Follow(follow, func(s connector.Step) {
		step++
		if err := c.API.Progress(report, t.ID, step, summary(s)); err != nil {
			log.Warn("reporting progress", "err", err)
		}
	}, msgs.add)
	msgs.close()

	mu.Lock()
	wasCancelled := cancelled
	mu.Unlock()
	usage := func() { c.reportUsage(report, ctx.Done(), log, t.ID, rt, ctxID, in0, out0) }
	switch {
	case wasCancelled:
		if err := c.API.CancelAck(report, t.ID); err != nil {
			log.Warn("acknowledging the cancel", "err", err)
		}
		log.Info("task cancelled")
	case err != nil && ctx.Err() != nil:
		// The connector is stopping: end the turn too, so nothing runs that no one reports.
		if cerr := turn.Cancel(report); cerr != nil {
			log.Warn("cancelling the turn", "err", cerr)
		}
		fail(stoppedMessage)
	case err != nil:
		if cerr := turn.Cancel(report); cerr != nil {
			log.Warn("cancelling the turn", "err", cerr)
		}
		fail("lost the agent's turn: " + err.Error())
	case res.State == a2a.TaskStateCompleted || res.State == a2a.TaskStateInputRequired:
		out := res.Reply
		if res.State == a2a.TaskStateInputRequired && res.Message != "" {
			out = res.Message
		}
		if err := c.API.Complete(report, t, out); err != nil {
			log.Warn("reporting the task complete", "err", err)
		}
		log.Info("task completed")
	default:
		msg := res.Message
		if msg == "" {
			msg = "the agent's turn ended " + strings.ToLower(strings.TrimPrefix(string(res.State), "TASK_STATE_"))
		}
		fail(msg)
	}
	return usage
}

func turnID(t Turn) string {
	if ct, ok := t.(*connector.Turn); ok {
		return string(ct.ID)
	}
	return ""
}

// reportUsage reports the tokens the task's turn spent, read from its session's metering once
// that holds still (the pipeline rolls up about once a minute), as one row for the agent's model.
// A connector that is stopping (hurry closed) reports what the metering has at once.
func (c *Connector) reportUsage(ctx context.Context, hurry <-chan struct{}, log *slog.Logger, taskID string, rt Runtime, ctxID string, in0, out0 int64) {
	settle, wait := or(c.UsageSettle, 70*time.Second), or(c.UsageWait, 5*time.Minute)
	poll := min(settle/4, 15*time.Second)
	deadline := time.Now().Add(wait)
	var in, out int64
	var since time.Time
	for stop := false; ; {
		i, o, err := c.Usage(ctx, rt.Agent, ctxID)
		switch {
		case err != nil:
			log.Warn("reading the session's usage", "err", err)
		case i != in || o != out:
			in, out, since = i, o, time.Now()
		}
		moved := in > in0 || out > out0
		if stop || (moved && time.Since(since) >= settle) || time.Now().After(deadline) {
			break
		}
		select {
		case <-hurry:
			stop = true
		case <-time.After(poll):
		}
	}
	if in <= in0 && out <= out0 {
		log.Info("no usage to report")
		return
	}
	row := Usage{Provider: RuntimeType, Model: rt.Model, InputTokens: max(in-in0, 0), OutputTokens: max(out-out0, 0)}
	if err := c.API.ReportUsage(ctx, taskID, []Usage{row}); err != nil {
		log.Warn("reporting usage", "err", err)
	}
}

// messages sends a task's answer text as it comes, at most every flush.
type messages struct {
	c      *Connector
	ctx    context.Context
	taskID string
	log    *slog.Logger

	mu      sync.Mutex
	pending strings.Builder
	seq     int
	stop    chan struct{}
	done    chan struct{}
}

func newMessages(c *Connector, ctx context.Context, taskID string, flush time.Duration, log *slog.Logger) *messages {
	m := &messages{c: c, ctx: ctx, taskID: taskID, log: log, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(m.done)
		t := time.NewTicker(flush)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				m.flush()
				return
			case <-t.C:
				m.flush()
			}
		}
	}()
	return m
}

func (m *messages) add(text string) {
	m.mu.Lock()
	m.pending.WriteString(text)
	m.mu.Unlock()
}

func (m *messages) flush() {
	m.mu.Lock()
	text := m.pending.String()
	m.pending.Reset()
	if text == "" {
		m.mu.Unlock()
		return
	}
	m.seq++
	msg := Message{Seq: m.seq, Type: "text", Content: text, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	m.mu.Unlock()
	if err := m.c.API.Messages(m.ctx, m.taskID, []Message{msg}); err != nil {
		m.log.Warn("reporting messages", "err", err)
	}
}

func (m *messages) close() {
	close(m.stop)
	<-m.done
}
