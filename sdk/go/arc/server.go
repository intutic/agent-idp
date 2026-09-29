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
}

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
}

// NewServer builds the server for agent over rt.
func NewServer(rt *Runtime, agent Agent) *Server {
	s := &Server{rt: rt, agent: agent, mux: http.NewServeMux(), history: newHistories(1000, 100)}
	s.handler = a2asrv.NewHandler(a2asrv.AgentExecutorFunc(s.execute))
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
		}
		if json.Unmarshal(body, &envelope) == nil && strings.Contains(envelope.Method, "/") {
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

// execute answers one message: the agent's Reply over the context's history, as one A2A
// message (so message/send and SendMessage return a Message, and a stream is that one event).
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
		if ec.ServiceParams != nil {
			for k, v := range ec.ServiceParams.List() {
				headers[strings.ToLower(k)] = v
			}
		}
		turn := Turn{Prompt: prompt.String(), History: s.history.get(ec.ContextID), SessionID: session, ContextID: ec.ContextID, Headers: headers}
		reply, err := s.agent.Reply(ctx, turn)
		if err != nil {
			yield(nil, err)
			return
		}
		s.history.add(ec.ContextID, turn.Prompt, reply.Text)
		msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(reply.Text))
		msg.ContextID = ec.ContextID
		msg.Metadata = reply.Metadata
		yield(msg, nil)
	}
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
