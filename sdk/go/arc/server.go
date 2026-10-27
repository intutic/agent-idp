package arc

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	grpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Turn is one message to the agent: its text, the conversation before it (user and assistant
// messages, oldest first), and the session and context it belongs to.
type Turn struct {
	Prompt    string
	History   []ChatMessage
	SessionID string
	ContextID string
	// Headers are the call's request headers (JSON-RPC) or metadata (gRPC), names lower-cased.
	Headers map[string][]string
	// Emit reports a step of the turn as it happens, to a client following the turn's task. It is
	// never nil, safe from any goroutine, and a no-op once Reply has returned. EventText events
	// are answer text: when a Reply emits any, they are the answer streamed, and Reply.Text is
	// the whole of it.
	Emit func(Event)
}

// Event is one step of a turn (ARC v0.3 §5): answer text, or what the agent did on the way.
type Event struct {
	Kind string
	Text string
	Data map[string]any
}

// The kinds of Event.
const (
	EventText       = "text"
	EventThinking   = "thinking"
	EventToolUse    = "tool-use"
	EventToolResult = "tool-result"
	EventStatus     = "status"
	EventLog        = "log"
)

// Reply is the agent's answer to a Turn; Metadata is carried on the A2A message.
type Reply struct {
	Text     string
	Metadata map[string]any
}

// Agent is what a harness supplies: its card and how it answers.
type Agent struct {
	Name        string
	Description string
	Version     string
	// Skills are the agent's own; the SDK adds one per bound tool.
	Skills []a2a.AgentSkill
	Reply  func(ctx context.Context, turn Turn) (Reply, error)
}

// Server serves an Agent. Handle adds routes of the harness's own (a debug endpoint, say).
type Server struct {
	rt       *Runtime
	agent    Agent
	mux      *http.ServeMux
	handler  a2asrv.RequestHandler
	history  *histories
	cardJSON a2asrv.AgentCardProducer

	mu      sync.Mutex
	running map[a2a.TaskID]context.CancelFunc
}

// NewServer builds the server for agent over rt.
func NewServer(rt *Runtime, agent Agent) *Server {
	s := &Server{rt: rt, agent: agent, mux: http.NewServeMux(), history: newHistories(1000, 100),
		running: map[a2a.TaskID]context.CancelFunc{}}
	s.handler = replayEnded{a2asrv.NewHandler(executor{s}, a2asrv.WithTaskStore(newTasks(rt.Workspace)))}
	s.cardJSON = a2av0.NewAgentCardProducer(a2asrv.AgentCardProducerFn(s.card))
	cardHandler := a2asrv.NewAgentCardHandler(s.cardJSON)
	v1 := a2asrv.NewJSONRPCHandler(s.handler)
	v0 := a2av0.NewJSONRPCHandler(s.handler)
	s.mux.Handle("GET "+a2asrv.WellKnownAgentCardPath, cardHandler)
	s.mux.Handle("GET /readyz", cardHandler) // ready is "can serve the card"; it never calls the model
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.mux.Handle("POST /{$}", s.requireToken(dispatch(v0, v1)))
	return s
}

// Handle registers an additional HTTP route.
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// ServeHTTP serves the card and the JSON-RPC endpoint.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// replyModeHeader tells the executor how a send wants its answer: replyModeMessage for a
// blocking send, which answers one message as it always has; anything else runs the turn as a
// task. Set by dispatch (and the gRPC interceptor) from the request itself; a caller's own value
// is dropped.
const (
	replyModeHeader  = "X-Arc-Reply-Mode"
	replyModeMessage = "message"
)

// dispatch sends a JSON-RPC request to the v0.3 handler when its method is a v0.3 one (they
// all have a "/": message/send, tasks/get, ...) and to the v1.0 handler otherwise (SendMessage,
// GetTask, ...; an unparseable body too, which it answers -32700).
func dispatch(v0, v1 http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var envelope struct {
			Method string `json:"method"`
			Params struct {
				Configuration struct {
					Blocking          *bool `json:"blocking"`
					ReturnImmediately bool  `json:"returnImmediately"`
				} `json:"configuration"`
			} `json:"params"`
		}
		parsed := json.Unmarshal(body, &envelope) == nil
		r.Header.Del(replyModeHeader)
		if cfg := envelope.Params.Configuration; parsed && (envelope.Method == "message/send" || envelope.Method == "SendMessage") &&
			!cfg.ReturnImmediately && (cfg.Blocking == nil || *cfg.Blocking) {
			r.Header.Set(replyModeHeader, replyModeMessage)
		}
		if parsed && strings.Contains(envelope.Method, "/") {
			v0.ServeHTTP(w, r)
			return
		}
		v1.ServeHTTP(w, r)
	})
}

// requireToken enforces ARC_INBOUND_TOKEN on a JSON-RPC call.
func (s *Server) requireToken(next http.Handler) http.Handler {
	if s.rt.InboundToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !bearerMatches(r.Header.Get("Authorization"), s.rt.InboundToken) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"unauthorized: a bearer token is required"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerMatches(header, token string) bool {
	got, ok := strings.CutPrefix(header, "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// card is the agent's A2A card: JSON-RPC at the agent's address in v1.0 and v0.3, gRPC when
// served, streaming, and a skill per bound tool.
func (s *Server) card(ctx context.Context) (*a2a.AgentCard, error) {
	ifaces := []*a2a.AgentInterface{
		{URL: s.rt.A2AURL, ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: a2a.Version},
		{URL: s.rt.A2AURL, ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: a2av0.Version},
	}
	if u := s.grpcURL(); u != "" {
		ifaces = append(ifaces, &a2a.AgentInterface{URL: u, ProtocolBinding: a2a.TransportProtocolGRPC, ProtocolVersion: a2a.Version})
	}
	skills := append([]a2a.AgentSkill{}, s.agent.Skills...)
	discover, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, t := range s.rt.BoundTools(discover) {
		skills = append(skills, a2a.AgentSkill{
			ID: "tool-" + t.Binding + "-" + t.Name, Name: t.Name, Description: t.Description,
			Tags: []string{"tool", t.Binding},
		})
	}
	card := &a2a.AgentCard{
		Name: s.agent.Name, Description: s.agent.Description, Version: s.agent.Version,
		SupportedInterfaces: ifaces,
		Capabilities:        a2a.AgentCapabilities{Streaming: true},
		DefaultInputModes:   []string{"text"},
		DefaultOutputModes:  []string{"text"},
		Skills:              skills,
	}
	if s.rt.InboundToken != "" {
		card.SecuritySchemes = a2a.NamedSecuritySchemes{"bearer": a2a.HTTPAuthSecurityScheme{Scheme: "Bearer"}}
		card.SecurityRequirements = a2a.SecurityRequirementsOptions{{"bearer": {}}}
	}
	return card, nil
}

// grpcURL is the address the card advertises for gRPC: ARC_GRPC_URL, or the A2A address's
// host on ARC_GRPC_PORT; "" when gRPC is not served.
func (s *Server) grpcURL() string {
	if s.rt.GRPCPort == "" {
		return ""
	}
	if s.rt.GRPCURL != "" {
		return s.rt.GRPCURL
	}
	u, err := url.Parse(s.rt.A2AURL)
	if err != nil || u.Hostname() == "" {
		return net.JoinHostPort("localhost", s.rt.GRPCPort)
	}
	return net.JoinHostPort(u.Hostname(), s.rt.GRPCPort)
}

// replayEnded answers a resubscription to a task that has ended with the task as it ended and its
// final status (ARC-17: a client whose stream broke after the end still learns it), where a2asrv
// refuses one. A task still running is a2asrv's to stream.
type replayEnded struct{ a2asrv.RequestHandler }

func (h replayEnded) SubscribeToTask(ctx context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	task, err := h.GetTask(ctx, &a2a.GetTaskRequest{ID: req.ID})
	if err != nil || !task.Status.State.Terminal() {
		return h.RequestHandler.SubscribeToTask(ctx, req)
	}
	return func(yield func(a2a.Event, error) bool) {
		if !yield(task, nil) {
			return
		}
		final := &a2a.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: task.Status}
		yield(final, nil)
	}
}

// executor runs the agent's turns for a2asrv: a blocking send answers one message; any other
// send (a stream, or one that asks not to wait) runs as a task a2asrv stores, which GetTask,
// CancelTask and SubscribeToTask then answer for (ARC-14..17).
type executor struct{ s *Server }

func (e executor) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return e.s.execute(ctx, ec)
}

// Cancel stops the task's turn (its context ends, so a harness's model call or subprocess
// started with it does too) and reports the task canceled.
func (e executor) Cancel(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.s.mu.Lock()
		stop := e.s.running[ec.TaskID]
		e.s.mu.Unlock()
		if stop != nil {
			stop()
		}
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCanceled, nil), nil)
	}
}

func (s *Server) execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		var prompt strings.Builder
		if ec.Message != nil {
			for _, p := range ec.Message.Parts {
				if t, ok := p.Content.(a2a.Text); ok {
					prompt.WriteString(string(t))
				}
			}
		}
		session := ""
		if v, ok := ec.ServiceParams.Get(SessionHeader); ok && len(v) > 0 {
			session = v[0]
		}
		headers := map[string][]string{}
		asMessage := false
		if ec.ServiceParams != nil {
			for k, v := range ec.ServiceParams.List() {
				if strings.EqualFold(k, replyModeHeader) {
					asMessage = len(v) > 0 && v[0] == replyModeMessage
					continue
				}
				headers[strings.ToLower(k)] = v
			}
		}
		turnCtx, stop := context.WithCancel(withTurnSession(ctx, session))
		defer stop()
		if s.rt.TurnTimeout > 0 {
			var cancelTimeout context.CancelFunc
			turnCtx, cancelTimeout = context.WithTimeout(turnCtx, s.rt.TurnTimeout)
			defer cancelTimeout()
		}
		turn := Turn{Prompt: prompt.String(), History: s.history.get(ec.ContextID), SessionID: session, ContextID: ec.ContextID, Headers: headers}
		if asMessage {
			turn.Emit = func(Event) {}
			reply, err := s.agent.Reply(turnCtx, turn)
			if err != nil {
				yield(nil, s.turnError(turnCtx, err))
				return
			}
			s.history.add(ec.ContextID, turn.Prompt, reply.Text)
			msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(reply.Text))
			msg.ContextID = ec.ContextID
			msg.Metadata = reply.Metadata
			yield(msg, nil)
			return
		}

		s.mu.Lock()
		s.running[ec.TaskID] = stop
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.running, ec.TaskID)
			s.mu.Unlock()
		}()
		if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) || !yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, nil), nil) {
			return
		}
		// Reply runs on its own goroutine and its events come back over a channel, so Emit is
		// safe from any goroutine and every yield happens here.
		events := make(chan Event, 64)
		var done sync.WaitGroup
		var closed sync.Once
		var emitMu sync.Mutex
		finished := false
		turn.Emit = func(ev Event) {
			emitMu.Lock()
			defer emitMu.Unlock()
			if !finished {
				events <- ev
			}
		}
		var reply Reply
		var replyErr error
		if session != "" && s.rt.ModelBaseURL != "" {
			go s.watchHolds(turnCtx, session, turn.Emit)
		}
		done.Add(1)
		go func() {
			defer done.Done()
			reply, replyErr = s.agent.Reply(turnCtx, turn)
			emitMu.Lock()
			finished = true
			emitMu.Unlock()
			closed.Do(func() { close(events) })
		}()
		artifact := a2a.ArtifactID(string(ec.TaskID) + "-reply")
		seq, streamedText := 0, false
		for ev := range events {
			seq++
			if !yield(eventFor(ec, artifact, ev, seq, !streamedText), nil) {
				stop()
				for range events { //nolint:revive // drain so Reply's Emit never blocks
				}
				done.Wait()
				return
			}
			streamedText = streamedText || ev.Kind == EventText
		}
		done.Wait()
		if replyErr != nil {
			if turnCtx.Err() != nil && ctx.Err() == nil && !errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
				return // canceled: Cancel has reported it
			}
			msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart(s.turnError(turnCtx, replyErr).Error()))
			yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateFailed, msg), nil)
			return
		}
		s.history.add(ec.ContextID, turn.Prompt, reply.Text)
		if !streamedText {
			ae := a2a.NewArtifactUpdateEvent(ec, artifact, a2a.NewTextPart(reply.Text))
			ae.Append, ae.Artifact.Name = false, "reply"
			if !yield(ae, nil) {
				return
			}
		}
		msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart(reply.Text))
		msg.Metadata = reply.Metadata
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, msg), nil)
	}
}

// holdPoll is how often a running task's guardian holds are checked.
var holdPoll = 2 * time.Second

// watchHolds reports, until ctx ends, the model calls the guardian holds for the session: a
// status step when one starts waiting for a person's approval and when it stops. The task
// stays working: the approval is an approver's to give (an ApprovalRequest), not the task's
// caller's, so the task asks its caller for nothing.
func (s *Server) watchHolds(ctx context.Context, session string, emit func(Event)) {
	pending := map[string]Hold{}
	tick := time.NewTicker(holdPoll)
	defer tick.Stop()
	for {
		now := map[string]Hold{}
		for _, h := range s.rt.Holds(ctx, session) {
			now[h.Namespace+"/"+h.Name] = h
		}
		for key, h := range now {
			if _, ok := pending[key]; !ok {
				emit(Event{Kind: EventStatus, Text: "waiting for approval " + key + ": " + h.Reason, Data: holdData(h, "Pending")})
			}
		}
		for key, h := range pending {
			if _, ok := now[key]; !ok {
				emit(Event{Kind: EventStatus, Text: "approval " + key + " resolved", Data: holdData(h, "Resolved")})
			}
		}
		pending = now
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func holdData(h Hold, phase string) map[string]any {
	return map[string]any{"agentidp.approval": map[string]any{"namespace": h.Namespace, "name": h.Name, "rule": h.Rule,
		"reason": h.Reason, "since": h.Since, "expiresAt": h.ExpiresAt, "phase": phase}}
}

// turnError names a turn that ran out of time as such; any other error is the agent's.
func (s *Server) turnError(turnCtx context.Context, err error) error {
	if errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("the turn ran past its %s timeout (AGENTIDP_TURN_TIMEOUT_SECONDS)", s.rt.TurnTimeout)
	}
	return fmt.Errorf("agent failed: %w", err)
}

// eventFor is one step of a task as an A2A event: answer text as an update of the task's reply
// artifact, any other step as a working status update whose message carries the step as a data
// part. Both carry the step's kind and sequence number in their metadata (ARC v0.3 §5).
func eventFor(ec *a2asrv.ExecutorContext, artifact a2a.ArtifactID, ev Event, seq int, firstText bool) a2a.Event {
	meta := map[string]any{"agentidp.seq": seq, "agentidp.event": ev.Kind}
	if ev.Kind == EventText {
		ae := a2a.NewArtifactUpdateEvent(ec, artifact, a2a.NewTextPart(ev.Text))
		ae.Append, ae.Artifact.Name, ae.Metadata = !firstText, "reply", meta
		return ae
	}
	data := map[string]any{"kind": ev.Kind, "text": ev.Text, "data": ev.Data}
	if ev.Data == nil {
		data["data"] = map[string]any{}
	}
	parts := []*a2a.Part{a2a.NewDataPart(map[string]any{"agentidp.event": data})}
	if ev.Text != "" {
		parts = append([]*a2a.Part{a2a.NewTextPart(ev.Text)}, parts...)
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, parts...)
	msg.Metadata = meta
	su := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, msg)
	su.Metadata = meta
	return su
}

// ListenAndServe serves A2A on addr (":8080" when empty) and, when ARC_GRPC_PORT is set,
// gRPC on that port, until ctx ends.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	if addr == "" {
		addr = ":8080"
	}
	srv := &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 2)
	tls := s.rt.TLSCertFile != "" && s.rt.TLSKeyFile != ""
	go func() {
		if tls {
			errs <- srv.ListenAndServeTLS(s.rt.TLSCertFile, s.rt.TLSKeyFile)
			return
		}
		errs <- srv.ListenAndServe()
	}()
	var gs *grpc.Server
	if s.rt.GRPCPort != "" {
		var err error
		if gs, err = s.grpcServer(tls); err != nil {
			return err
		}
		lis, err := net.Listen("tcp", ":"+s.rt.GRPCPort)
		if err != nil {
			return fmt.Errorf("gRPC listener: %w", err)
		}
		go func() { errs <- gs.Serve(lis) }()
	}
	log.Printf("%s: serving A2A on %s (gRPC port %q, model %q at %q, %d tool binding(s))",
		s.agent.Name, addr, s.rt.GRPCPort, s.rt.ModelName, s.rt.ModelBaseURL, len(s.rt.Tools))
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if gs != nil {
			gs.GracefulStop()
		}
		return srv.Shutdown(shutdown)
	case err := <-errs:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) grpcServer(useTLS bool) (*grpc.Server, error) {
	var opts []grpc.ServerOption
	if useTLS {
		creds, err := credentials.NewServerTLSFromFile(s.rt.TLSCertFile, s.rt.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("gRPC TLS: %w", err)
		}
		opts = append(opts, grpc.Creds(creds))
	}
	if s.rt.InboundToken != "" {
		check := func(ctx context.Context) error {
			md, _ := metadata.FromIncomingContext(ctx)
			for _, v := range md.Get("authorization") {
				if bearerMatches(v, s.rt.InboundToken) {
					return nil
				}
			}
			return status.Error(codes.Unauthenticated, "a bearer token is required")
		}
		opts = append(opts,
			grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
				if err := check(ctx); err != nil {
					return nil, err
				}
				return h(ctx, req)
			}),
			grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
				if err := check(ss.Context()); err != nil {
					return err
				}
				return h(srv, ss)
			}))
	}
	// A blocking SendMessage answers one message, as over JSON-RPC (dispatch): the interceptor
	// says so in the call's metadata, which reaches the executor as a service param.
	opts = append(opts, grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		md = md.Copy()
		md.Delete(replyModeHeader)
		if send, ok := req.(*a2apb.SendMessageRequest); ok && info.FullMethod == a2apb.A2AService_SendMessage_FullMethodName &&
			!send.GetConfiguration().GetReturnImmediately() {
			md.Set(replyModeHeader, replyModeMessage)
		}
		return h(metadata.NewIncomingContext(ctx, md), req)
	}))
	gs := grpc.NewServer(opts...)
	grpcv1.NewHandler(s.handler).RegisterWith(gs)
	return gs, nil
}

// Serve runs agent over the environment's Runtime on :8080 (PORT overrides) until the process
// is stopped.
func Serve(rt *Runtime, agent Agent) error {
	addr := ":8080"
	if p := os.Getenv("PORT"); p != "" {
		addr = ":" + p
	}
	return NewServer(rt, agent).ListenAndServe(context.Background(), addr)
}

// histories keeps each context's conversation, bounded in contexts (oldest dropped first) and
// in messages per context.
type histories struct {
	mu          sync.Mutex
	byContext   map[string][]ChatMessage
	order       []string
	maxContexts int
	maxMessages int
}

func newHistories(maxContexts, maxMessages int) *histories {
	return &histories{byContext: map[string][]ChatMessage{}, maxContexts: maxContexts, maxMessages: maxMessages}
}

func (h *histories) get(contextID string) []ChatMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ChatMessage(nil), h.byContext[contextID]...)
}

func (h *histories) add(contextID, prompt, reply string) {
	if contextID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	msgs, seen := h.byContext[contextID]
	if !seen {
		h.order = append(h.order, contextID)
		if len(h.order) > h.maxContexts {
			delete(h.byContext, h.order[0])
			h.order = h.order[1:]
		}
	}
	msgs = append(msgs, ChatMessage{Role: "user", Content: prompt}, ChatMessage{Role: "assistant", Content: reply})
	if len(msgs) > h.maxMessages {
		msgs = msgs[len(msgs)-h.maxMessages:]
	}
	h.byContext[contextID] = msgs
}
