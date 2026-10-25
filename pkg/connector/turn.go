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

// Package connector runs a RuntimeConnector: an agent product's runtime protocol served from
// the platform. A product's task runs as a turn of a ManagedAgent, sent through the gateway like
// any other caller's (docs/guides/products-on-the-platform.md); this package holds the parts every
// product shares, and pkg/connector/<product> speaks the product's protocol.
package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
)

// Step is one step of a turn other than its answer text: the agent's thinking, a tool call or
// its result, a status line (Agent Runtime Contract 0.3, §3a "Steps").
type Step struct {
	Seq  int
	Kind string
	Text string
}

// Result is how a turn ended.
type Result struct {
	State a2a.TaskState
	// Reply is the agent's answer.
	Reply string
	// Message is the final status message's text: why it failed, or what it asks.
	Message string
}

// Turns starts turns of agents through the gateway.
type Turns struct {
	// HTTP carries the calls; its transport is wrapped to add the gateway bearer.
	HTTP *http.Client
	// TokenFile holds the bearer the gateway requires: the pod's projected service-account token
	// for the gateway's audience, read on every call because the kubelet rotates it.
	TokenFile string
	// RetryWait is the first wait before following a task again after its stream broke
	// (default 2 s, doubling to 30 s).
	RetryWait time.Duration
	// MaxRetries bounds how many times in a row a broken stream is followed again (default 12).
	MaxRetries int
}

type bearer struct {
	file string
	next http.RoundTripper
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(b.file)
	if err != nil {
		return nil, fmt.Errorf("reading the gateway token: %w", err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return b.next.RoundTrip(req)
}

func (t *Turns) client(ctx context.Context, endpoint string) (*a2aclient.Client, error) {
	hc := &http.Client{Timeout: 0}
	if t.HTTP != nil {
		*hc = *t.HTTP
	}
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	if t.TokenFile != "" {
		hc.Transport = bearer{file: t.TokenFile, next: next}
	}
	return a2aclient.NewFromEndpoints(ctx,
		[]*a2a.AgentInterface{a2a.NewAgentInterface(endpoint, a2a.TransportProtocolJSONRPC)},
		a2aclient.WithJSONRPCTransport(hc))
}

// Turn is a running turn: a task of the agent.
type Turn struct {
	ID    a2a.TaskID
	c     *a2aclient.Client
	turns *Turns
}

// Start sends text (and data, a data part, when set) to the agent at endpoint in conversation
// contextID without waiting, and answers the task the turn runs as.
func (t *Turns) Start(ctx context.Context, endpoint, contextID, text string, data map[string]any) (*Turn, error) {
	c, err := t.client(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	parts := a2a.ContentParts{a2a.NewTextPart(text)}
	if data != nil {
		parts = append(parts, a2a.NewDataPart(data))
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, parts...)
	msg.ContextID = contextID
	res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		return nil, fmt.Errorf("sending the turn: %w", err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		return nil, fmt.Errorf("the agent answered a %T, not the task its turn runs as", res)
	}
	return &Turn{ID: task.ID, c: c, turns: t}, nil
}

// Cancel cancels the turn.
func (t *Turn) Cancel(ctx context.Context) error {
	_, err := t.c.CancelTask(ctx, &a2a.CancelTaskRequest{ID: t.ID})
	if errors.Is(err, a2a.ErrTaskNotCancelable) {
		return nil // it ended first
	}
	return err
}

// follower turns a task's events into steps, answer text and an end.
type follower struct {
	lastSeq int
	reply   string
	sent    int
	onStep  func(Step)
	onText  func(string)
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

func textOf(parts a2a.ContentParts) string {
	var b strings.Builder
	for _, p := range parts {
		if p != nil {
			b.WriteString(p.Text())
		}
	}
	return b.String()
}

// step reports msg as a step if it is one this follower has not reported.
func (f *follower) step(msg *a2a.Message) {
	if msg == nil {
		return
	}
	seq := intOf(msg.Metadata["agentidp.seq"])
	kind, _ := msg.Metadata["agentidp.event"].(string)
	if kind == "" || kind == "text" || seq <= f.lastSeq {
		return
	}
	f.lastSeq = seq
	text := ""
	for _, p := range msg.Parts {
		if d, ok := p.Data().(map[string]any); ok {
			if ev, ok := d["agentidp.event"].(map[string]any); ok {
				text, _ = ev["text"].(string)
			}
		}
	}
	if text == "" {
		text = textOf(msg.Parts)
	}
	f.onStep(Step{Seq: seq, Kind: kind, Text: text})
}

// text reports what of reply has not been reported.
func (f *follower) text(reply string) {
	if len(reply) > f.sent && strings.HasPrefix(reply, f.reply[:f.sent]) {
		f.onText(reply[f.sent:])
		f.sent = len(reply)
	}
	if len(reply) >= len(f.reply) {
		f.reply = reply
	}
}

func replyOf(task *a2a.Task) string {
	var b strings.Builder
	for _, a := range task.Artifacts {
		if a != nil {
			b.WriteString(textOf(a.Parts))
		}
	}
	return b.String()
}

// end answers the result of a task in state st, or false while it runs. A task that waits for
// an approval (its status names the ApprovalRequest, agentidp.approval) still runs: an approver
// decides it, not the connector, and the turn goes on.
func (f *follower) end(st a2a.TaskStatus) (Result, bool) {
	if !st.State.Terminal() && st.State != a2a.TaskStateInputRequired && st.State != a2a.TaskStateAuthRequired {
		return Result{}, false
	}
	if st.State == a2a.TaskStateInputRequired && st.Message != nil {
		if _, approval := st.Message.Metadata["agentidp.approval"]; approval {
			return Result{}, false
		}
	}
	r := Result{State: st.State, Reply: f.reply}
	if st.Message != nil {
		r.Message = textOf(st.Message.Parts)
	}
	if r.Reply == "" && st.State == a2a.TaskStateCompleted {
		r.Reply = r.Message
	}
	return r, true
}

// Follow follows the turn until it ends, reporting each step and the answer's text as it comes;
// a broken stream is followed again, the task as it now stands first (Agent Runtime Contract
// 0.3, ARC-17), so nothing is reported twice or missed. A turn that waits for an approval is
// followed through the wait; one that asks its caller for input ends the follow: a product's
// task has no one to answer it.
func (t *Turn) Follow(ctx context.Context, onStep func(Step), onText func(string)) (Result, error) {
	f := &follower{onStep: onStep, onText: onText}
	wait, maxRetries := t.turns.RetryWait, t.turns.MaxRetries
	if wait <= 0 {
		wait = 2 * time.Second
	}
	if maxRetries <= 0 {
		maxRetries = 12
	}
	for failures := 0; ; {
		res, done, err := t.follow(ctx, f)
		if done {
			return res, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		// A harness need not replay a task that has ended (a2a-go's own server refuses to): the
		// task as it stands says how it ended.
		if task, gerr := t.c.GetTask(ctx, &a2a.GetTaskRequest{ID: t.ID}); gerr == nil {
			for _, m := range task.History {
				f.step(m)
			}
			f.text(replyOf(task))
			if res, done := f.end(task.Status); done {
				return res, nil
			}
		}
		if err == nil {
			failures = 0 // the stream ended cleanly before the task did; follow it again
		} else if failures++; failures > maxRetries {
			return Result{}, fmt.Errorf("following task %s: %w", t.ID, err)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (t *Turn) follow(ctx context.Context, f *follower) (Result, bool, error) {
	artifacts := map[a2a.ArtifactID]string{}
	var order []a2a.ArtifactID
	replyNow := func() string {
		var b strings.Builder
		for _, id := range order {
			b.WriteString(artifacts[id])
		}
		return b.String()
	}
	for ev, err := range t.c.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: t.ID}) {
		if err != nil {
			return Result{}, false, err
		}
		switch e := ev.(type) {
		case *a2a.Task:
			for _, m := range e.History {
				f.step(m)
			}
			order, artifacts = order[:0], map[a2a.ArtifactID]string{}
			for _, a := range e.Artifacts {
				if a != nil {
					order = append(order, a.ID)
					artifacts[a.ID] = textOf(a.Parts)
				}
			}
			f.text(replyOf(e))
			if r, done := f.end(e.Status); done {
				return r, true, nil
			}
		case *a2a.TaskArtifactUpdateEvent:
			if e.Artifact == nil {
				continue
			}
			if _, seen := artifacts[e.Artifact.ID]; !seen {
				order = append(order, e.Artifact.ID)
			}
			if e.Append {
				artifacts[e.Artifact.ID] += textOf(e.Artifact.Parts)
			} else {
				artifacts[e.Artifact.ID] = textOf(e.Artifact.Parts)
			}
			f.text(replyNow())
		case *a2a.TaskStatusUpdateEvent:
			f.step(e.Status.Message)
			if r, done := f.end(e.Status); done {
				return r, true, nil
			}
		case *a2a.Message:
			// An agent that answers with a message has ended its turn with it.
			f.text(textOf(e.Parts))
			return Result{State: a2a.TaskStateCompleted, Reply: f.reply}, true, nil
		}
	}
	return Result{}, false, nil
}
