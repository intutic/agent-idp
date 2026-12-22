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

// Package apiserver is the platform's read/aggregation API and console host (row 5, M28).
// The Kubernetes API stays the write API and the authority: every request is authenticated
// with a TokenReview and then served by a client that IMPERSONATES the caller, so RBAC is
// enforced by the kube-apiserver on every read and on the one write (an approval decision),
// and nothing here grants anything. What the API adds is aggregation: an agent with its card,
// its sessions, its 24 h / 30 d usage and its anomalies from the metering store in one answer
// — store data is released only after the impersonated read of the owning object succeeded.
// The console (a static Preact app embedded in the binary) is served at /console/ and calls
// the API with the bearer token the user pastes (kubectl create token, kubelogin); OIDC
// PKCE is phase 2, the chart ships no identity provider. The same API is also a gRPC service
// (grpc.go, proto/agentidp/platform/v1) on the same port — gRPC, gRPC-Web and Connect — with
// the same authentication and one thing JSON cannot do well: a watch of the approval inbox.
package apiserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/grpcreflect"
	"github.com/coreos/go-oidc/v3/oidc"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/platformpb/platformpbconnect"
)

// DefaultPort is where the API listens (TLS).
const DefaultPort = 8091

// RBAC the server itself needs: TokenReviews to authenticate callers, and impersonation to act
// as them — user name, groups and UID, which is what RBAC decides on. A token's extras (the
// credential id a ServiceAccount token carries, say) are reported on /me but not impersonated:
// each extra key is its own RBAC resource under userextras, and impersonating them buys nothing.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=uids,verbs=impersonate
// +kubebuilder:rbac:groups="",resources=users;groups;serviceaccounts,verbs=impersonate

// Store is the subset of *metering.Store the API aggregates; nil disables usage/anomalies.
type Store interface {
	SumByAgent(ctx context.Context, agent string) (metering.AgentUsage, error)
	SumByAgentSince(ctx context.Context, agent string, since time.Time) (metering.AgentUsage, error)
	SumByTenantSince(ctx context.Context, tenant string, since time.Time) (metering.AgentUsage, error)
	SumMemberReportedByAgentSince(ctx context.Context, agent string, since time.Time) ([]metering.ClusterUsage, error)
	SumMemberReportedByTenantSince(ctx context.Context, tenant string, since time.Time) ([]metering.ClusterUsage, error)
	CountAnomaliesSince(ctx context.Context, agent string, since time.Time) (int, error)
	ListAnomaliesSince(ctx context.Context, agent string, since time.Time, limit int) ([]metering.Anomaly, error)
}

// Server is the manager Runnable.
type Server struct {
	// Config is the operator's own connection: TokenReviews are created with it, and every
	// per-caller client is a copy of it with impersonation set.
	Config *rest.Config
	Scheme *runtime.Scheme
	// Mapper is shared by the per-caller clients so no request pays for discovery.
	Mapper meta.RESTMapper
	Store  Store
	// Addr defaults to ":8091".
	Addr string
	// CertDir holds tls.crt and tls.key (cert-manager in the chart); empty generates a
	// self-signed certificate at start, for development only.
	CertDir string
	// Console is the built console (index.html at its root); nil serves a 404 at /console/.
	Console fs.FS
	// Now is for tests.
	Now func() time.Time

	// Authenticate resolves a bearer token to a user; nil uses TokenReview against Config.
	Authenticate func(ctx context.Context, token string) (*User, error)
	// OIDC, when set, also accepts ID tokens from that provider (oidc.go).
	OIDC *OIDCConfig
	// DexURL, when set, is the bundled Dex's in-cluster address, served under /dex/.
	DexURL string

	// The conversations API (conversations.go): Client is the operator's own client, for what
	// the API writes on a caller's behalf once the caller's rights are checked; Sessions opens
	// conversations as the gateway does; GatewayURL is the shared Gateway every turn goes
	// through, with the caller's own token, which GatewayAudience names (a service-account token
	// for it is accepted here too). GatewayClient defaults to one with no deadline.
	Client          client.Client
	Sessions        SessionBroker
	GatewayURL      string
	GatewayAudience string
	GatewayClient   *http.Client

	tokens   sync.Map // token → cachedUser
	mu       sync.Mutex
	kube     kubernetes.Interface
	verifier *oidc.IDTokenVerifier
}

// User is the authenticated caller, as TokenReview reports it.
type User struct {
	Name   string              `json:"username"`
	UID    string              `json:"uid,omitempty"`
	Groups []string            `json:"groups,omitempty"`
	Extra  map[string][]string `json:"extra,omitempty"`
}

type cachedUser struct {
	user    *User
	expires time.Time
}

const tokenCacheTTL = 60 * time.Second

var _ manager.Runnable = (*Server)(nil)

// NeedLeaderElection: every replica may serve.
func (s *Server) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (s *Server) Start(ctx context.Context) error {
	addr := s.Addr
	if addr == "" {
		addr = fmt.Sprintf(":%d", DefaultPort)
	}
	tlsConfig, err := s.tlsConfig()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: s.Handler(), TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServeTLS("", "") }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// Handler is the routed API + console, for tests and Start.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/me", s.authed(s.handleMe))
	mux.HandleFunc("GET /api/v1/namespaces", s.authed(s.handleNamespaces))
	mux.HandleFunc("GET /api/v1/agents", s.authed(s.handleAgents))
	mux.HandleFunc("GET /api/v1/agents/{namespace}/{name}", s.authed(s.handleAgent))
	mux.HandleFunc("GET /api/v1/efficiency", s.authed(s.handleEfficiency))
	mux.HandleFunc("GET /api/v1/sessions", s.authed(s.handleSessions))
	mux.HandleFunc("GET /api/v1/tenants", s.authed(s.handleTenants))
	mux.HandleFunc("GET /api/v1/approvals", s.authed(s.handleApprovals))
	mux.HandleFunc("POST /api/v1/approvals/{namespace}/{name}/decision", s.authed(s.handleDecision))
	mux.HandleFunc("POST /api/v1/sessions", s.authed(s.handleCreateSession))
	mux.HandleFunc("POST /api/v1/sessions/{namespace}/{name}/messages", s.authed(s.handleSendMessage))
	mux.HandleFunc("GET /api/v1/sessions/{namespace}/{name}/tasks/{task}", s.authed(s.handleTask("tasks/get")))
	mux.HandleFunc("POST /api/v1/sessions/{namespace}/{name}/tasks/{task}/cancel", s.authed(s.handleTask("tasks/cancel")))
	mux.HandleFunc("POST /api/v1/sessions/{namespace}/{name}/end", s.authed(s.handleEndSession))
	mux.HandleFunc("GET /api/v1/sessions/{namespace}/{name}/usage", s.authed(s.handleSessionUsage))
	path, grpcHandler := s.grpcHandler()
	mux.Handle(path, grpcHandler)
	mux.Handle(grpcreflect.NewHandlerV1(grpcreflect.NewStaticReflector(platformpbconnect.PlatformServiceName)))
	mux.Handle(grpcreflect.NewHandlerV1Alpha(grpcreflect.NewStaticReflector(platformpbconnect.PlatformServiceName)))
	mux.HandleFunc("GET /api/v1/auth/config", s.handleAuthConfig)
	if s.DexURL != "" {
		if proxy, err := dexProxy(s.DexURL); err == nil {
			mux.Handle("/dex/", proxy)
		}
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /console/", http.StripPrefix("/console/", s.consoleHandler()))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/console/", http.StatusFound) })
	return mux
}

// caller is one authenticated request's identity and impersonating client.
type caller struct {
	user   *User
	client client.WithWatch
	token  string // the bearer it authenticated with, which a turn carries to the gateway
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, c *caller)

// authed authenticates the bearer token and builds the caller's impersonating client.
func (s *Server) authed(next handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := s.callerFor(r)
		if err != nil {
			var re *requestError
			if errors.As(err, &re) && re.status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", re.challenge)
			}
			writeFailure(w, err)
			return
		}
		next(w, r, c)
	}
}

// callerFor authenticates the request's bearer token and builds the caller's impersonating
// client — shared by the JSON handlers and the gRPC/Connect service.
func (s *Server) callerFor(r *http.Request) (*caller, error) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	if token == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return nil, &requestError{status: http.StatusUnauthorized, challenge: `Bearer realm="agent-idp"`,
			msg: "a bearer token is required (kubectl create token <serviceaccount>, or your kubeconfig's token)"}
	}
	user, err := s.authenticate(r.Context(), token)
	if err != nil {
		return nil, &requestError{status: http.StatusUnauthorized, challenge: `Bearer realm="agent-idp", error="invalid_token"`,
			msg: "token rejected: " + err.Error()}
	}
	c, err := s.clientFor(user)
	if err != nil {
		return nil, &requestError{status: http.StatusInternalServerError, msg: "building the caller's client: " + err.Error()}
	}
	return &caller{user: user, client: c, token: token}, nil
}

// requestError is a failure the API itself decides (bad input, conflict, no token), as
// opposed to an impersonated call's Kubernetes error.
type requestError struct {
	status    int
	msg       string
	challenge string // WWW-Authenticate, for a 401
}

func (e *requestError) Error() string { return e.msg }

func (s *Server) authenticate(ctx context.Context, token string) (*User, error) {
	now := s.now()
	if v, ok := s.tokens.Load(token); ok {
		if cu := v.(cachedUser); cu.expires.After(now) {
			return cu.user, nil
		}
		s.tokens.Delete(token)
	}
	if s.fromOIDCIssuer(token) {
		u, expiry, err := s.authenticateOIDC(ctx, token)
		if err != nil {
			return nil, err
		}
		s.tokens.Store(token, cachedUser{user: u, expires: minTime(now.Add(tokenCacheTTL), expiry)})
		return u, nil
	}
	if s.Authenticate != nil {
		return s.Authenticate(ctx, token)
	}
	kube, err := s.kubeClient()
	if err != nil {
		return nil, err
	}
	review, err := kube.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token},
	}, metav1CreateOptions())
	if err != nil {
		return nil, fmt.Errorf("TokenReview: %w", err)
	}
	if !review.Status.Authenticated && s.GatewayAudience != "" {
		// A service-account token for the gateway: one token for both, since every turn the API
		// sends goes through the gateway with it.
		review, err = kube.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
			Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{s.GatewayAudience}},
		}, metav1CreateOptions())
		if err != nil {
			return nil, fmt.Errorf("TokenReview: %w", err)
		}
	}
	if !review.Status.Authenticated {
		if review.Status.Error != "" {
			return nil, errors.New(review.Status.Error)
		}
		return nil, errors.New("not authenticated")
	}
	u := &User{Name: review.Status.User.Username, UID: review.Status.User.UID, Groups: review.Status.User.Groups}
	if len(review.Status.User.Extra) > 0 {
		u.Extra = map[string][]string{}
		for k, v := range review.Status.User.Extra {
			u.Extra[k] = []string(v)
		}
	}
	s.tokens.Store(token, cachedUser{user: u, expires: now.Add(tokenCacheTTL)})
	return u, nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (s *Server) kubeClient() (kubernetes.Interface, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kube == nil {
		k, err := kubernetes.NewForConfig(s.Config)
		if err != nil {
			return nil, err
		}
		s.kube = k
	}
	return s.kube, nil
}

// clientFor is an uncached controller-runtime client acting as user (name, UID, groups): the
// kube-apiserver applies the user's own RBAC to every call.
func (s *Server) clientFor(user *User) (client.WithWatch, error) {
	cfg := rest.CopyConfig(s.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user.Name, UID: user.UID, Groups: user.Groups}
	return client.NewWithWatch(cfg, client.Options{Scheme: s.Scheme, Mapper: s.Mapper})
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// writeError answers a JSON error; a Kubernetes Forbidden/NotFound keeps its status.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg, "status": status})
}

// writeKubeError maps an impersonated call's error onto the response: the caller's own 403
// and 404 pass through, anything else is a 502 with the message.
func writeKubeError(w http.ResponseWriter, err error) {
	if status, ok := errors.AsType[*apierrors.StatusError](err); ok {
		code := int(status.ErrStatus.Code)
		if code == 0 {
			code = http.StatusBadGateway
		}
		writeError(w, code, status.ErrStatus.Message)
		return
	}
	writeError(w, http.StatusBadGateway, err.Error())
}

// writeFailure answers a core method's error: the API's own status, or the Kubernetes one.
func writeFailure(w http.ResponseWriter, err error) {
	if re, ok := errors.AsType[*requestError](err); ok {
		writeError(w, re.status, re.msg)
		return
	}
	writeKubeError(w, err)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// tlsConfig loads CertDir's pair or generates a self-signed one for development.
func (s *Server) tlsConfig() (*tls.Config, error) {
	if s.CertDir != "" {
		cert, err := tls.LoadX509KeyPair(filepath.Join(s.CertDir, "tls.crt"), filepath.Join(s.CertDir, "tls.key"))
		if err != nil {
			return nil, fmt.Errorf("loading the API server certificate from %s: %w", s.CertDir, err)
		}
		return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
	}
	cert, err := selfSigned()
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	hostname, _ := os.Hostname()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "agent-idp-api (self-signed, development only)"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost", hostname},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
