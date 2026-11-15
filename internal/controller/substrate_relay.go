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

package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// relayReviewTTL is how long a reviewed relay token's namespace is remembered, and
// relayRefusedTTL a refused one (so junk tokens cost the API server little).
const (
	relayReviewTTL  = time.Minute
	relayRefusedTTL = 10 * time.Second
	// relayReviewRate bounds the TokenReviews the relay sends for tokens it has not seen, so a
	// stream of distinct junk tokens costs the API server at most this many reviews a second.
	relayReviewRate  = 20
	relayReviewBurst = 40
)

// relayActorRE is an actor name: a DNS label, so no list, path or atespace hides in one.
var relayActorRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// SubstrateRelay passes sandbox servers' requests to Agent Substrate's router. The router admits
// only the SPIFFE IDs its install lists, and each server has its own, so the relay is the one
// listed. It checks a caller's projected token (audience substrate.RelayAudience) by TokenReview,
// admits only the server of a SandboxService on a sandbox class, and only to that service's own
// actors (by their template), the daemon's two calls, and forwards with the operator's pod
// certificate. kagent's actors share the namespace's atespace, so the namespace alone is not enough.
// The chart runs it in its own Deployment (--substrate-relay-only) under the operator's identity.
type SubstrateRelay struct {
	Client client.Client
	API    ateapipb.ControlClient
	Addr   string
	Router *url.URL
	TLS    *tls.Config

	mu       sync.Mutex
	limit    *rate.Limiter       // TokenReviews for unseen tokens; nil until first use
	reviewed map[string]reviewed // token → its service account, "" if refused
	owners   map[string]reviewed // "<atespace>/<actor>" → its service
}

type reviewed struct {
	name  string
	until time.Time
}

// NeedLeaderElection is false: every replica serves.
func (r *SubstrateRelay) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (r *SubstrateRelay) Start(ctx context.Context) error {
	srv := &http.Server{Addr: r.Addr, Handler: r.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	logf.FromContext(ctx).Info("Serving the Substrate relay", "addr", r.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// relayed reports whether req is one of the daemon's calls the relay carries.
func relayed(req *http.Request) bool {
	switch req.URL.Path {
	case "/exec":
		return req.Method == http.MethodPost
	case "/files":
		return req.Method == http.MethodPost || req.Method == http.MethodGet
	}
	return false
}

// Handler is the relay.
func (r *SubstrateRelay) Handler() http.Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = r.TLS
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(r.Router)
			pr.Out.Header.Del(substrate.RelayTokenHeader)
		},
		Transport:     transport,
		FlushInterval: -1,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !relayed(req) {
			http.Error(w, "the relay carries only the sandbox daemon's POST /exec, POST /files and GET /files", http.StatusForbidden)
			return
		}
		ns, sa, err := r.caller(req.Context(), req.Header.Get(substrate.RelayTokenHeader))
		if errors.Is(err, errRelayBusy) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		svc, ok := strings.CutSuffix(sa, sandboxserver.ServerName(""))
		ss := &platformv1beta1.SandboxService{}
		sub := false
		if ok && r.Client.Get(req.Context(), client.ObjectKey{Namespace: ns, Name: svc}, ss) == nil {
			sub, _ = onSubstrate(req.Context(), r.Client, ss)
		}
		if !sub {
			http.Error(w, "only a sandbox class's SandboxService server may use the relay", http.StatusForbidden)
			return
		}
		target := req.Header.Values(substrate.TargetActorHeader)
		if len(target) != 1 {
			http.Error(w, "one "+substrate.TargetActorHeader+" header is required", http.StatusBadRequest)
			return
		}
		atespace, name, ok := strings.Cut(target[0], "/")
		if !ok || atespace != ns || !relayActorRE.MatchString(name) {
			http.Error(w, "the server of "+ns+"/"+svc+" reaches only actors in atespace "+ns, http.StatusForbidden)
			return
		}
		if owner, err := r.ownerOf(req.Context(), ns, name); err != nil || owner != svc {
			http.Error(w, "actor "+target[0]+" is not a sandbox of "+ns+"/"+svc, http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, req)
	})
}

// ownerOf answers the SandboxService actor's template belongs to (an actor keeps its template).
func (r *SubstrateRelay) ownerOf(ctx context.Context, atespace, name string) (string, error) {
	key, now := atespace+"/"+name, time.Now()
	r.mu.Lock()
	if got, ok := r.owners[key]; ok && now.Before(got.until) {
		r.mu.Unlock()
		return got.name, nil
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, sandboxserver.CallTimeout)
	defer cancel()
	actor, err := r.API.GetActor(ctx, &ateapipb.GetActorRequest{Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: name}})
	if err != nil {
		return "", err
	}
	svc, _ := sandboxserver.TemplateService(actor.GetActorTemplate().GetName())
	r.mu.Lock()
	if r.owners == nil || len(r.owners) > 10000 {
		r.owners = map[string]reviewed{}
	}
	r.owners[key] = reviewed{name: svc, until: now.Add(relayReviewTTL)}
	r.mu.Unlock()
	return svc, nil
}

// errRelayBusy is a token the relay could not review now: too many unseen tokens this second.
var errRelayBusy = errors.New("the relay is reviewing too many new tokens: retry shortly")

// caller answers the namespace and name of the service account the token belongs to.
func (r *SubstrateRelay) caller(ctx context.Context, token string) (string, string, error) {
	if token == "" {
		return "", "", errors.New(substrate.RelayTokenHeader + " is required")
	}
	refused := errors.New("the token is not a service account's for this relay")
	now := time.Now()
	r.mu.Lock()
	got, ok := r.reviewed[token]
	r.mu.Unlock()
	if !ok || !now.Before(got.until) {
		r.mu.Lock()
		if r.limit == nil {
			r.limit = rate.NewLimiter(relayReviewRate, relayReviewBurst)
		}
		allowed := r.limit.Allow()
		r.mu.Unlock()
		if !allowed {
			return "", "", errRelayBusy
		}
		review := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{
			Token: token, Audiences: []string{substrate.RelayAudience}}}
		if err := r.Client.Create(ctx, review); err != nil {
			return "", "", errors.New("the token could not be reviewed")
		}
		got = reviewed{until: now.Add(relayRefusedTTL)}
		st := review.Status
		if st.Authenticated && (len(st.Audiences) == 0 || slices.Contains(st.Audiences, substrate.RelayAudience)) {
			got = reviewed{name: st.User.Username, until: now.Add(relayReviewTTL)}
		}
		r.mu.Lock()
		if r.reviewed == nil || len(r.reviewed) > 10000 {
			r.reviewed = map[string]reviewed{}
		}
		r.reviewed[token] = got
		r.mu.Unlock()
	}
	ns, sa, err := serviceaccount.SplitUsername(got.name)
	if got.name == "" || err != nil {
		return "", "", refused
	}
	return ns, sa, nil
}
