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

package sessionrouter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Push notifications (A2A) are the platform's to deliver, never the sandbox's: a sandbox has no
// route out. The router answers the push-config methods itself, keeps each task's configs
// (PushStore), follows the task through itself (a resubscribe, so every route and translation
// applies) and POSTs each of its events to each callback.

// pushOps are the push-config methods, in A2A v0.3 and v1.0.
var pushOps = map[string]string{
	"tasks/pushNotificationConfig/set": "set", "tasks/pushNotificationConfig/get": "get",
	"tasks/pushNotificationConfig/list": "list", "tasks/pushNotificationConfig/delete": "delete",
	"CreateTaskPushNotificationConfig": "set", "GetTaskPushNotificationConfig": "get",
	"ListTaskPushNotificationConfigs": "list", "DeleteTaskPushNotificationConfig": "delete",
}

// PushScope is where a task runs: one conversation's sandbox (Session), or an agent's own.
type PushScope struct {
	Namespace, Agent, Session string
}

// PushConfig is one callback for one task.
type PushConfig struct {
	// TaskID is the harness's own id for the task.
	TaskID string `json:"taskId"`
	ID     string `json:"id"`
	URL    string `json:"url"`
	// Token is sent back on every notification (A2A-Notification-Token), for the receiver to
	// tell its notifications from forged ones.
	Token string `json:"token,omitempty"`
	// Scheme and Credentials authenticate the platform to the receiver (Bearer, Basic).
	Scheme      string `json:"scheme,omitempty"`
	Credentials string `json:"credentials,omitempty"`
	// V1 says the config was set in A2A v1.0, and its notifications are v1.0 StreamResponses.
	V1 bool `json:"v1,omitempty"`
}

// PushTask is a task with callbacks.
type PushTask struct {
	Scope  PushScope
	TaskID string
}

// PushStore keeps push configs (internal/controller: a Secret per conversation or agent, since a
// config carries the receiver's credential).
type PushStore interface {
	Put(ctx context.Context, scope PushScope, cfg PushConfig) error
	List(ctx context.Context, scope PushScope, taskID string) ([]PushConfig, error)
	Delete(ctx context.Context, scope PushScope, taskID, id string) (bool, error)
	// Pending lists every task that has callbacks; Done forgets a task's.
	Pending(ctx context.Context) ([]PushTask, error)
	Done(ctx context.Context, scope PushScope, taskID string) error
}

// Push delivers push notifications.
type Push struct {
	Store PushStore
	// AllowCIDRs are the addresses a callback may be on besides the public internet (the
	// platform's own receivers): the cluster's and the loopback ranges are refused otherwise,
	// and a callback on them may use http. Every other callback is https.
	AllowCIDRs []*net.IPNet
	// Client sends the notifications; nil uses one that refuses, at connect time, an address
	// the URL check would have (so a name that resolves elsewhere later is still refused).
	Client *http.Client
	// Leading reports whether this replica delivers (one replica does); nil means it does.
	Leading func() bool

	once    sync.Once
	client  *http.Client
	mu      sync.Mutex
	running map[PushTask]context.CancelFunc
}

func (p *Push) leading() bool { return p.Leading == nil || p.Leading() }

func blockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

func (p *Push) allowed(ip net.IP) bool {
	for _, n := range p.AllowCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// CheckURL refuses a callback the platform will not call: not http(s), on a refused address, or
// http on the public internet.
func (p *Push) CheckURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("the push url %q is not an http(s) URL", raw)
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("resolving the push url's host %s: %w", u.Hostname(), err)
	}
	for _, ip := range ips {
		switch {
		case p.allowed(ip):
		case blockedIP(ip):
			return fmt.Errorf("the push url's host %s is %s, an address the platform does not call", u.Hostname(), ip)
		case u.Scheme != "https":
			return fmt.Errorf("the push url %q must be https", raw)
		}
	}
	return nil
}

func (p *Push) httpClient() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	p.once.Do(func() {
		dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || (blockedIP(ip) && !p.allowed(ip)) {
				return fmt.Errorf("the push target %s is an address the platform does not call", host)
			}
			return nil
		}}
		p.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext, ForceAttemptHTTP2: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	})
	return p.client
}

// pushRequest is a push-config call's params, in either version.
type pushRequest struct {
	ID       string `json:"id"`
	TaskID   string `json:"taskId"`
	ConfigID string `json:"pushNotificationConfigId"`
	// v0.3 set: the config under pushNotificationConfig; v1.0 set: the config's fields inline.
	Config *pushConfigDoc `json:"pushNotificationConfig"`
	pushConfigDoc
}

type pushConfigDoc struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Token string `json:"token"`
	Auth  *struct {
		Schemes     []string `json:"schemes"` // v0.3
		Scheme      string   `json:"scheme"`  // v1.0
		Credentials string   `json:"credentials"`
	} `json:"authentication"`
}

func (d pushConfigDoc) config(taskID string, v1 bool) PushConfig {
	c := PushConfig{TaskID: taskID, ID: d.ID, URL: d.URL, Token: d.Token, V1: v1}
	if c.ID == "" {
		c.ID = "default"
	}
	if d.Auth != nil {
		c.Scheme, c.Credentials = d.Auth.Scheme, d.Auth.Credentials
		if c.Scheme == "" && len(d.Auth.Schemes) > 0 {
			c.Scheme = d.Auth.Schemes[0]
		}
	}
	return c
}

// configDoc is a config as a push-config call answers it (its credentials left out).
func configDoc(c PushConfig, taskID string) map[string]any {
	inner := map[string]any{"id": c.ID, "url": c.URL}
	if c.Token != "" {
		inner["token"] = c.Token
	}
	if c.Scheme != "" {
		if c.V1 {
			inner["authentication"] = map[string]any{"scheme": c.Scheme}
		} else {
			inner["authentication"] = map[string]any{"schemes": []string{c.Scheme}}
		}
	}
	if c.V1 {
		inner["taskId"] = taskID
		return inner
	}
	return map[string]any{"taskId": taskID, "pushNotificationConfig": inner}
}

// pushCall is one push-config call: which task (as the caller knows it, and as its harness
// does), which config, and how to answer it.
type pushCall struct {
	w                            http.ResponseWriter
	id                           json.RawMessage
	op                           string
	v1                           bool
	clientTask, taskID, configID string
	params                       pushRequest
	scope                        PushScope
}

func (c *pushCall) answer(result any) {
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "result": result})
	c.w.Header().Set("Content-Type", "application/json")
	_, _ = c.w.Write(out)
}

func (c *pushCall) fail(code int, message string) {
	writeJSONRPCErrorID(c.w, http.StatusOK, c.id, code, message)
}

// parsePushCall reads a push-config call's task and config ids in either version (v0.3's get,
// list and delete name the task by params.id; v1.0's the config).
func parsePushCall(w http.ResponseWriter, id json.RawMessage, method string, body []byte, scope PushScope) (*pushCall, bool) {
	c := &pushCall{w: w, id: id, op: pushOps[method], v1: !strings.Contains(method, "/"), scope: scope}
	var env struct {
		Params pushRequest `json:"params"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		c.fail(-32602, "invalid push-config params: "+err.Error())
		return nil, false
	}
	c.params = env.Params
	c.clientTask, c.configID = c.params.TaskID, c.params.ConfigID
	if c.clientTask == "" || (!c.v1 && c.op != "set") {
		c.clientTask = c.params.ID
	}
	if c.v1 && c.op != "set" {
		c.configID = c.params.ID
	}
	c.taskID = c.clientTask
	if scope.Session != "" {
		if s, raw, ok := UnscopeTaskID(c.clientTask); ok {
			if s != scope.Session {
				c.fail(taskNotFound, "task not found: "+c.clientTask)
				return nil, false
			}
			c.taskID = raw
		}
	}
	if c.taskID == "" {
		c.fail(-32602, "a push-config call names its task")
		return nil, false
	}
	return c, true
}

// servePush answers a push-config call for a task in scope.
func (r *Router) servePush(w http.ResponseWriter, req *http.Request, id json.RawMessage, method string, body []byte, scope PushScope) {
	c, ok := parsePushCall(w, id, method, body, scope)
	if !ok {
		return
	}
	switch c.op {
	case "set":
		r.pushSet(req.Context(), c)
	case "get", "list":
		r.pushGet(req.Context(), c)
	case "delete":
		if c.configID == "" {
			c.configID = "default"
		}
		if _, err := r.Push.Store.Delete(req.Context(), c.scope, c.taskID, c.configID); err != nil {
			c.fail(-32000, "push notifications: "+err.Error())
			return
		}
		if c.v1 {
			c.answer(map[string]any{})
		} else {
			c.answer(nil)
		}
	}
}

func (r *Router) pushSet(ctx context.Context, c *pushCall) {
	doc := c.params.pushConfigDoc
	doc.ID = c.params.ID // v1.0: the config's own fields, its id included, are the params'
	if c.params.Config != nil {
		doc = *c.params.Config
	}
	cfg := doc.config(c.taskID, c.v1)
	if err := r.Push.CheckURL(ctx, cfg.URL); err != nil {
		c.fail(-32602, err.Error())
		return
	}
	if !r.taskExists(ctx, c.scope, c.clientTask) {
		c.fail(taskNotFound, "task not found: "+c.clientTask)
		return
	}
	if err := r.Push.Store.Put(ctx, c.scope, cfg); err != nil {
		c.fail(-32000, "push notifications: "+err.Error())
		return
	}
	r.Push.start(r, PushTask{Scope: c.scope, TaskID: c.taskID})
	c.answer(configDoc(cfg, c.clientTask))
}

func (r *Router) pushGet(ctx context.Context, c *pushCall) {
	cfgs, err := r.Push.Store.List(ctx, c.scope, c.taskID)
	if err != nil {
		c.fail(-32000, "push notifications: "+err.Error())
		return
	}
	docs := []any{}
	for _, cfg := range cfgs {
		if c.op == "list" || c.configID == "" || cfg.ID == c.configID {
			docs = append(docs, configDoc(cfg, c.clientTask))
		}
	}
	switch {
	case c.op == "list" && c.v1:
		c.answer(map[string]any{"configs": docs})
	case c.op == "list":
		c.answer(docs)
	case len(docs) == 0:
		c.fail(-32602, "no push config "+c.configID+" for task "+c.clientTask)
	default:
		c.answer(docs[0])
	}
}

// inlinePush is a push config a send carries (configuration.pushNotificationConfig).
func inlinePush(body []byte) (*pushConfigDoc, bool) {
	var env struct {
		Method string `json:"method"`
		Params struct {
			Configuration struct {
				Push *pushConfigDoc `json:"pushNotificationConfig"`
			} `json:"configuration"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &env) != nil || !sendMethods[env.Method] || env.Params.Configuration.Push == nil {
		return nil, false
	}
	return env.Params.Configuration.Push, true
}

// pushInline keeps the push config a send carried for the task it started.
func (r *Router) pushInline(ctx context.Context, doc *pushConfigDoc, method string, scope PushScope, tasks []TaskState) {
	if err := r.Push.CheckURL(ctx, doc.URL); err != nil {
		log.Printf("sessionrouter: the push config a send carried is refused: %v", err)
		return
	}
	for _, t := range tasks {
		if err := r.Push.Store.Put(ctx, scope, doc.config(t.ID, !strings.Contains(method, "/"))); err != nil {
			log.Printf("sessionrouter: keeping the push config of task %s: %v", t.ID, err)
			continue
		}
		r.Push.start(r, PushTask{Scope: scope, TaskID: t.ID})
	}
}

// internal is a request the router makes of itself, for a task in scope.
func internalRequest(ctx context.Context, scope PushScope, body []byte) *http.Request {
	path := "/"
	if scope.Session == "" {
		path = AgentPath(scope.Namespace, scope.Agent)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if scope.Session != "" {
		req.Header.Set(SessionHeader, scope.Session)
		req.Header.Set(AgentHeader, scope.Namespace+"/"+scope.Agent)
	}
	return req
}

func (r *Router) clientTaskID(scope PushScope, taskID string) string {
	if scope.Session == "" {
		return taskID
	}
	return ScopeTaskID(scope.Session, taskID)
}

// taskExists asks the task's harness for it.
func (r *Router) taskExists(ctx context.Context, scope PushScope, clientTask string) bool {
	body := fmt.Appendf(nil, `{"jsonrpc":"2.0","id":"agentidp-push","method":"tasks/get","params":{"id":%q}}`, clientTask)
	rec := &bufferWriter{header: http.Header{}}
	r.ServeHTTP(rec, internalRequest(ctx, scope, body))
	var reply struct {
		Result map[string]any `json:"result"`
	}
	return json.Unmarshal(rec.buf.Bytes(), &reply) == nil && reply.Result != nil
}

// bufferWriter is a ResponseWriter that keeps the reply.
type bufferWriter struct {
	header http.Header
	buf    bytes.Buffer
	code   int
}

func (b *bufferWriter) Header() http.Header         { return b.header }
func (b *bufferWriter) Write(p []byte) (int, error) { return b.buf.Write(p) }
func (b *bufferWriter) WriteHeader(code int)        { b.code = code }

// pipeWriter is a ResponseWriter whose body is read as it is written.
type pipeWriter struct {
	header http.Header
	w      *io.PipeWriter
}

func (p *pipeWriter) Header() http.Header         { return p.header }
func (p *pipeWriter) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeWriter) WriteHeader(int)             {}
func (p *pipeWriter) Flush()                      {}

// Run keeps, while this replica leads, one delivery going for every task with callbacks, until
// ctx ends: a set call starts one at once, and this picks up the rest (after a restart, or a
// change of leader) every interval.
func (p *Push) Run(ctx context.Context, r *Router, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if p.leading() {
			if tasks, err := p.Store.Pending(ctx); err != nil {
				log.Printf("sessionrouter: listing the tasks with push callbacks: %v", err)
			} else {
				for _, pt := range tasks {
					p.start(r, pt)
				}
			}
		} else {
			p.stopAll()
		}
		select {
		case <-ctx.Done():
			p.stopAll()
			return
		case <-t.C:
		}
	}
}

func (p *Push) stopAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, cancel := range p.running {
		cancel()
		delete(p.running, k)
	}
}

// start delivers pt's notifications, unless that already runs here or another replica leads.
func (p *Push) start(r *Router, pt PushTask) {
	if !p.leading() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running = map[PushTask]context.CancelFunc{}
	}
	if _, ok := p.running[pt]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.running[pt] = cancel
	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.running, pt)
			p.mu.Unlock()
			cancel()
		}()
		p.deliver(ctx, r, pt)
	}()
}

// deliver follows the task and posts its events until it ends: once in each A2A version a
// callback was set in.
func (p *Push) deliver(ctx context.Context, r *Router, pt PushTask) {
	wait := 2 * time.Second
	for ctx.Err() == nil {
		cfgs, err := p.Store.List(ctx, pt.Scope, pt.TaskID)
		if err != nil {
			log.Printf("sessionrouter: reading the push callbacks of task %s: %v", pt.TaskID, err)
		} else if len(cfgs) == 0 {
			return // every callback was deleted
		} else if ended := p.follow(ctx, r, pt, cfgs); ended {
			if err := p.Store.Done(ctx, pt.Scope, pt.TaskID); err != nil {
				log.Printf("sessionrouter: forgetting the push callbacks of ended task %s: %v", pt.TaskID, err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

// follow streams the task once through the router and posts each event to the callbacks of its
// version; ended reports the task's end (or that it is gone).
func (p *Push) follow(ctx context.Context, r *Router, pt PushTask, cfgs []PushConfig) (ended bool) {
	method := "tasks/resubscribe"
	for _, c := range cfgs {
		if c.V1 {
			method = "SubscribeToTask"
		}
	}
	body := fmt.Appendf(nil, `{"jsonrpc":"2.0","id":"agentidp-push","method":%q,"params":{"id":%q}}`, method, r.clientTaskID(pt.Scope, pt.TaskID))
	pr, pw := io.Pipe()
	req := internalRequest(ctx, pt.Scope, body)
	req.Header.Set("Accept", "text/event-stream")
	go func() {
		r.ServeHTTP(&pipeWriter{header: http.Header{}, w: pw}, req)
		_ = pw.Close()
	}()
	defer func() { _ = pr.Close() }()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 0, 64<<10), 32<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var reply struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(line), &reply) != nil {
			continue
		}
		if reply.Error != nil {
			return reply.Error.Code == taskNotFound // a task its harness forgot ended for its callbacks
		}
		for _, c := range cfgs {
			if c.V1 == (method == "SubscribeToTask") {
				p.post(ctx, c, reply.Result)
			}
		}
		for _, t := range frameTasks(append(append([]byte(`{"result":`), reply.Result...), '}'), method) {
			if t.Ended() {
				return true
			}
		}
	}
	return false
}

// post sends one notification, retrying a failure a few times.
func (p *Push) post(ctx context.Context, c PushConfig, event json.RawMessage) {
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(event))
		if err != nil {
			break
		}
		req.Header.Set("Content-Type", "application/json")
		if c.Token != "" {
			req.Header.Set("A2A-Notification-Token", c.Token)   // A2A v1.0
			req.Header.Set("X-A2A-Notification-Token", c.Token) // A2A v0.3
		}
		switch strings.ToLower(c.Scheme) {
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+c.Credentials)
		case "basic":
			req.Header.Set("Authorization", "Basic "+c.Credentials)
		}
		var resp *http.Response
		resp, err = p.httpClient().Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return
			}
			err = errors.New(resp.Status)
		}
	}
	log.Printf("sessionrouter: a push notification for task %s to %s failed: %v", c.TaskID, c.URL, err)
}
