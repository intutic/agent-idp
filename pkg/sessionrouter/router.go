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

// Package sessionrouter is the M5b session router: an HTTP reverse proxy that sends each
// request of a sandbox.scope=session agent to that session's own sandbox pod.
//
// Why it exists: the gateway picks an upstream at the request-headers phase, but the session
// is only known once the body has been read (the A2A contextId lives in the JSON-RPC body).
// The ext-proc hook (pkg/gatewayextproc) resolves the session there and stamps two request
// headers — x-agentidp-session and x-agentidp-agent — which reach the upstream. So for a
// session-scoped agent the gateway's upstream is this router, and the router does the
// second hop: it reads those headers, looks the AgentSession up, waits (bounded) for its
// sandbox to become Ready, and proxies to status.endpoint. It runs in the same pod as the
// ext-proc, in the operator's namespace, which every sandbox NetworkPolicy already admits.
//
// It deliberately never re-claims: a session whose claim expired is over (status.endedAt),
// and the router answers 410 so a client cannot silently continue a conversation in a fresh,
// empty sandbox believing it is the old one.
package sessionrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// Header names, duplicated from pkg/gatewayextproc rather than imported so this package
// stays free of the envoy control-plane dependency tree — the two must match (see
// pkg/harness/contract.go's SessionHeader doc for the same three-way duplication rule).
const (
	SessionHeader = "x-agentidp-session"
	AgentHeader   = "x-agentidp-agent"
)

// TargetKind says how a session's upstream is spoken to.
type TargetKind string

const (
	// TargetHTTP proxies the request as-is to Endpoint (a per-session sandbox pod).
	TargetHTTP TargetKind = "http"
	// TargetA2AGRPC bridges the JSON-RPC request to A2A gRPC on the kagent controller against
	// InstanceID (a kagent 1.0 AgentInstance).
	TargetA2AGRPC TargetKind = "a2a-grpc"
)

// Target is what the resolver knows about a session's upstream.
type Target struct {
	// Kind defaults to TargetHTTP.
	Kind TargetKind
	// Endpoint is the session's sandbox base URL (http://<fqdn>:8080), or for TargetA2AGRPC
	// the kagent controller's gRPC address. Empty while not Ready.
	Endpoint string
	// InstanceID is the kagent Session id for TargetA2AGRPC (its A2A contextId).
	InstanceID string
	// Namespace is the session's (and its agent's) namespace; with Agent it names the kagent
	// Agent a TargetA2AGRPC call is addressed to.
	Namespace string
	// Agent is the name of the ManagedAgent the session belongs to; a request routed to it on
	// behalf of another agent is refused.
	Agent string
	// ContextID is the conversation's contextId, which the kagent bridge restores on replies
	// (a kagent Session keeps a context id of its own).
	ContextID string
	// Ended reports a terminal session (status.endedAt set): nothing will ever serve it again.
	Ended bool
	// BearerToken, for TargetA2AGRPC, is the session's own model credential (its LiteLLM
	// virtual key) sent as the call's authorization metadata; kagent's ADK forwards it to the
	// model, which is how the call is attributed to the session. Empty sends none.
	BearerToken string
	// Versions are the A2A JSON-RPC versions the upstream answers ("1.0", "0.3"); empty means
	// both. A request in the other version is translated (translate.go).
	Versions []string
	// Reason is the human-readable state used in error bodies when Endpoint is empty.
	Reason string
}

// ActivityRecorder is told that a session is serving a request right now. The platform
// refreshes the session's idle TTL from it (the AgentSession's last-activity annotation), so
// a conversation that keeps talking keeps its sandbox. Implementations throttle themselves
// and never fail the request: a missed stamp only shortens an idle window, never a live one.
type ActivityRecorder interface {
	Touch(ctx context.Context, namespace, session string)
}

// EndpointResolver answers "where does session S of agent NS/NAME run right now?", and for an
// agent routed here whole (AgentPathPrefix), where the agent itself runs. ResolveAgent's Target
// carries no Agent and no Endpoint for an agent that does not exist.
type EndpointResolver interface {
	Resolve(ctx context.Context, namespace, sessionName string) (Target, error)
	ResolveAgent(ctx context.Context, namespace, agentName string) (Target, error)
}

// AgentPathPrefix is where the gateway sends an agent routed to the router whole rather than per
// session: an agent whose upstream speaks one A2A version, which the router translates for. The
// gateway rewrites /a2a/<ns>/<name>/ to AgentPath(ns, name); the router forwards what follows to
// the agent's upstream.
const AgentPathPrefix = "/agents/"

// AgentPath is the router path for agent namespace/name.
func AgentPath(namespace, name string) string {
	return AgentPathPrefix + namespace + "/" + name + "/"
}

// parseAgentPath splits a router path under AgentPathPrefix into the agent and the rest of the
// path, which is the upstream's.
func parseAgentPath(path string) (namespace, name, rest string, ok bool) {
	after, found := strings.CutPrefix(path, AgentPathPrefix)
	if !found {
		return "", "", "", false
	}
	parts := strings.SplitN(after, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}
	if len(parts) == 3 {
		rest = parts[2]
	}
	return parts[0], parts[1], "/" + rest, true
}

// Router is the http.Handler. Zero values of the tunables take the documented defaults.
type Router struct {
	Resolver EndpointResolver
	// ReadyTimeout bounds the wait for a session whose claim is not Ready yet (a cold start
	// from a zero-replica pool takes seconds; a pull, longer). Default 20s.
	ReadyTimeout time.Duration
	// PollInterval is how often the resolver is re-asked during that wait. Default 500ms.
	PollInterval time.Duration
	// Transport is the upstream transport; nil uses http.DefaultTransport.
	Transport http.RoundTripper
	// Bridge speaks A2A gRPC to kagent 1.0 instances (TargetA2AGRPC). Nil means such targets
	// are answered with 502.
	Bridge *A2ABridge
	// Activity, when set, is told about every routed request (see ActivityRecorder), and again
	// every ActivityInterval while one is still open: a task stream can outlast the session's
	// idle TTL, and the turn behind it is activity the whole time. Default one minute.
	Activity         ActivityRecorder
	ActivityInterval time.Duration
	// Tasks, when set, is told the states of the tasks every routed reply carried (see
	// TaskObserver and CheckTasks).
	Tasks TaskObserver
	// Push, when set, answers the push-config methods and delivers the notifications (push.go);
	// unset, they are answered as not supported.
	Push *Push
}

func (r *Router) readyTimeout() time.Duration {
	if r.ReadyTimeout > 0 {
		return r.ReadyTimeout
	}
	return 20 * time.Second
}

// keepActive touches the session every ActivityInterval until the request ends or the returned
// stop is called.
func (r *Router) keepActive(ctx context.Context, namespace, session string) (stop func()) {
	interval := r.ActivityInterval
	if interval <= 0 {
		interval = time.Minute
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				r.Activity.Touch(context.WithoutCancel(ctx), namespace, session)
			}
		}
	}()
	return func() { close(done) }
}

func (r *Router) pollInterval() time.Duration {
	if r.PollInterval > 0 {
		return r.PollInterval
	}
	return 500 * time.Millisecond
}

// rejectUnrouted answers a request the ext-proc stamped no session onto. It only does that for
// bodies that are not a parseable send, and for a task call whose id is not one this router
// handed out, so the JSON-RPC answer can be the one the agent itself would give (Agent Runtime
// Contract ARC-7/ARC-8, found live on the kagent 1.0 lane where both came back -32600): parse
// error → -32700, a task call → -32001 (task not found), another method → -32601, and -32600
// only for a send that somehow arrived without its headers.
func (r *Router) rejectUnrouted(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: reading request body: "+err.Error())
		return
	}
	var rpc jsonrpcRequest
	if err := json.Unmarshal(body, &rpc); err != nil {
		WriteJSONRPCError(w, http.StatusOK, -32700, "parse error: "+err.Error())
		return
	}
	switch {
	case taskMethods[rpc.Method]:
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, taskNotFound,
			"task not found: a task id of this agent is one its replies carried (agentidp:<session>:<id>)")
	case !sendMethods[rpc.Method]:
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, -32601, "method not found: "+rpc.Method)
	default:
		writeJSONRPCErrorID(w, http.StatusBadRequest, rpc.ID, -32600,
			fmt.Sprintf("session router: request carries no %s/%s headers (is it a message/send through the gateway?)", SessionHeader, AgentHeader))
	}
}

// taskNotFound is A2A's TaskNotFoundError code.
const taskNotFound = -32001

// ServeHTTP resolves the session named by the request's headers and proxies to its sandbox,
// scoping the task ids that cross (see taskscope.go); a request under AgentPathPrefix goes to
// the agent's own upstream instead.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if namespace, name, rest, ok := parseAgentPath(req.URL.Path); ok {
		r.serveAgent(w, req, namespace, name, rest)
		return
	}
	session := req.Header.Get(SessionHeader)
	namespace, agent, ok := ParseAgentHeader(req.Header.Get(AgentHeader))
	if session == "" || !ok {
		r.rejectUnrouted(w, req)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: reading request body: "+err.Error())
		return
	}
	var rpc jsonrpcRequest
	_ = json.Unmarshal(body, &rpc) // a body that does not parse is the upstream's to answer
	if body, err = unscopeRequest(body, session); err != nil {
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, taskNotFound, "task not found: "+err.Error())
		return
	}
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))

	if taskMethods[rpc.Method] {
		// A send may arrive a moment before its session exists (the broker just created it);
		// a task call never creates one, so a session the resolver does not know is no task.
		if t, err := r.Resolver.Resolve(req.Context(), namespace, session); err == nil && t.Agent == "" && !t.Ended {
			writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, taskNotFound, "task not found: no conversation "+session)
			return
		}
	}
	target, err := r.awaitTarget(req.Context(), namespace, session)
	switch {
	case errors.Is(err, errSessionEnded):
		WriteJSONRPCError(w, http.StatusGone, -32000, "session router: session "+session+" has ended; start a new conversation with a new contextId")
		return
	case errors.Is(err, errNotReady):
		w.Header().Set("Retry-After", "5")
		WriteJSONRPCError(w, http.StatusServiceUnavailable, -32000,
			fmt.Sprintf("session router: sandbox for session %s not ready within %s: %s", session, r.readyTimeout(), target.Reason))
		return
	case err != nil:
		WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: resolving session "+session+": "+err.Error())
		return
	}

	if target.Agent != "" && target.Agent != agent {
		// Only a forged task id names another agent's session: the ext-proc keys a send's
		// session on the calling agent.
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, taskNotFound, "task not found: session "+session+" is not a conversation with agent "+agent)
		return
	}

	scope := PushScope{Namespace: namespace, Agent: agent, Session: session}
	if _, ok := pushOps[rpc.Method]; ok {
		r.answerPush(w, req, rpc, body, scope)
		return
	}
	if r.Activity != nil {
		// The request is activity whether or not the upstream answers well; a failing turn
		// still means someone is using the session.
		r.Activity.Touch(context.WithoutCancel(req.Context()), namespace, session)
		defer r.keepActive(req.Context(), namespace, session)()
	}
	scoped := newScopingWriter(w, session, rpc.Method)
	// Deferred first, so it runs after finish has read the whole reply.
	defer r.afterReply(req, body, rpc.Method, scope, scoped)
	defer scoped.finish()
	w = scoped
	if target.Kind == TargetA2AGRPC {
		r.serveGRPC(w, req, target)
		return
	}
	r.forward(w, req, rpc.Method, target)
}

// forward sends a request to an HTTP target: proxied as it is when the upstream answers its A2A
// version, translated otherwise.
func (r *Router) forward(w http.ResponseWriter, req *http.Request, method string, target Target) {
	upstream, err := url.Parse(target.Endpoint)
	if err != nil || upstream.Host == "" {
		WriteJSONRPCError(w, http.StatusBadGateway, -32000, fmt.Sprintf("session router: unusable upstream endpoint %q", target.Endpoint))
		return
	}
	if needsTranslation(method, target.Versions) {
		base := *upstream
		base.Path = "/"
		r.translate(w, req, method, base.String(), target.Versions)
		return
	}
	r.proxy(w, req, upstream)
}

// serveAgent answers a request for an agent routed here whole: resolved by name, and forwarded
// to its upstream at rest (the path after AgentPath).
func (r *Router) serveAgent(w http.ResponseWriter, req *http.Request, namespace, name, rest string) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: reading request body: "+err.Error())
		return
	}
	var rpc jsonrpcRequest
	_ = json.Unmarshal(body, &rpc)
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	req.URL.Path, req.URL.RawPath = rest, ""
	scope := PushScope{Namespace: namespace, Agent: name}
	if _, ok := pushOps[rpc.Method]; ok {
		if t, err := r.Resolver.ResolveAgent(req.Context(), namespace, name); err != nil || t.Agent == "" {
			writeJSONRPCErrorID(w, http.StatusNotFound, rpc.ID, -32000, fmt.Sprintf("session router: no agent %s/%s", namespace, name))
			return
		}
		r.answerPush(w, req, rpc, body, scope)
		return
	}
	// An agent's own task ids pass as they are; the reply is read for the tasks it carries.
	watched := newScopingWriter(w, "", rpc.Method)
	defer r.afterReply(req, body, rpc.Method, scope, watched)
	defer watched.finish()
	w = watched

	deadline := time.Now().Add(r.readyTimeout())
	for {
		target, err := r.Resolver.ResolveAgent(req.Context(), namespace, name)
		switch {
		case err != nil:
			WriteJSONRPCError(w, http.StatusBadGateway, -32000, fmt.Sprintf("session router: resolving agent %s/%s: %v", namespace, name, err))
			return
		case target.Agent == "":
			writeJSONRPCErrorID(w, http.StatusNotFound, rpc.ID, -32000, fmt.Sprintf("session router: no agent %s/%s", namespace, name))
			return
		case target.Endpoint != "":
			r.forward(w, req, rpc.Method, target)
			return
		case time.Now().After(deadline):
			w.Header().Set("Retry-After", "5")
			WriteJSONRPCError(w, http.StatusServiceUnavailable, -32000,
				fmt.Sprintf("session router: agent %s/%s not ready within %s: %s", namespace, name, r.readyTimeout(), target.Reason))
			return
		}
		select {
		case <-req.Context().Done():
			return
		case <-time.After(r.pollInterval()):
		}
	}
}

var (
	errSessionEnded = errors.New("session ended")
	errNotReady     = errors.New("session sandbox not ready")
)

// awaitTarget polls the resolver until the session has an endpoint, has ended, or the ready
// budget is spent. The last Target seen is returned alongside the error so callers can quote
// its Reason.
func (r *Router) awaitTarget(ctx context.Context, namespace, session string) (Target, error) {
	deadline := time.Now().Add(r.readyTimeout())
	var last Target
	for {
		t, err := r.Resolver.Resolve(ctx, namespace, session)
		if err != nil {
			return last, err
		}
		last = t
		if t.Ended {
			return t, errSessionEnded
		}
		if t.Endpoint != "" {
			return t, nil
		}
		if time.Now().After(deadline) {
			return t, errNotReady
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(r.pollInterval()):
		}
	}
}

// proxy forwards req to upstream, path and body intact, Host rewritten. A sandbox whose pod
// is Ready but whose harness has not bound its port yet refuses connections for a moment —
// the same race the M15 e2e documents — so a dial refusal is retried within the ready budget
// by replaying the buffered body.
func (r *Router) proxy(w http.ResponseWriter, req *http.Request, upstream *url.URL) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: reading request body: "+err.Error())
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.Host = upstream.Host
			pr.SetXForwarded()
		},
		Transport: r.Transport,
	}

	deadline := time.Now().Add(r.readyTimeout())
	for {
		attempt := req.Clone(req.Context())
		attempt.Body = io.NopCloser(bytes.NewReader(body))
		attempt.ContentLength = int64(len(body))
		rec := &statusRecorder{ResponseWriter: w}
		var dialErr error
		rp.ErrorHandler = func(_ http.ResponseWriter, _ *http.Request, err error) { dialErr = err }
		rp.ServeHTTP(rec, attempt)
		if dialErr == nil {
			return
		}
		if !isConnectionRefused(dialErr) || time.Now().After(deadline) || rec.wrote {
			log.Printf("sessionrouter: upstream %s: %v", upstream.Host, dialErr)
			WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: upstream "+upstream.Host+": "+dialErr.Error())
			return
		}
		select {
		case <-req.Context().Done():
			return
		case <-time.After(r.pollInterval()):
		}
	}
}

// statusRecorder notes whether anything reached the client, so a retry never double-writes.
type statusRecorder struct {
	http.ResponseWriter
	wrote bool
}

func (s *statusRecorder) WriteHeader(code int) { s.wrote = true; s.ResponseWriter.WriteHeader(code) }

// Flush lets a streamed upstream reply (message/stream SSE) reach the client per event.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

func isConnectionRefused(err error) bool {
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return strings.Contains(opErr.Error(), "connection refused")
	}
	return strings.Contains(err.Error(), "connection refused")
}

// ParseAgentHeader splits "<namespace>/<name>".
func ParseAgentHeader(v string) (namespace, name string, ok bool) {
	namespace, name, found := strings.Cut(v, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return "", "", false
	}
	return namespace, name, true
}

// WriteJSONRPCError writes a JSON-RPC 2.0 error envelope (id null: the router did not parse
// the request) with the given HTTP status.
func WriteJSONRPCError(w http.ResponseWriter, status, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": code, "message": message},
	})
}

// answerPush answers a push-config call, or says the platform delivers none.
func (r *Router) answerPush(w http.ResponseWriter, req *http.Request, rpc jsonrpcRequest, body []byte, scope PushScope) {
	if r.Push == nil {
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, pushNotSupported, "push notifications are not configured on this platform")
		return
	}
	r.servePush(w, req, rpc.ID, rpc.Method, body, scope)
}

// pushNotSupported is A2A's PushNotificationNotSupportedError.
const pushNotSupported = -32003

// afterReply tells Tasks what a session's reply carried, and keeps the push config a send
// carried for the task it started.
func (r *Router) afterReply(req *http.Request, body []byte, method string, scope PushScope, w *scopingWriter) {
	seen := w.seen()
	if len(seen) == 0 {
		return
	}
	ctx := context.WithoutCancel(req.Context())
	if r.Tasks != nil && scope.Session != "" {
		r.Tasks.Observe(ctx, scope.Namespace, scope.Session, seen)
	}
	if doc, ok := inlinePush(body); ok && r.Push != nil {
		r.pushInline(ctx, doc, method, scope, seen)
	}
}
