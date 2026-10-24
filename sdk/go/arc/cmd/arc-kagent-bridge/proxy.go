package main

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
)

// sessionHeader is the header the harness carries on its model calls, naming the session the
// call belongs to (Agent Runtime Contract §5); the bridge sets it on each turn it forwards.
const sessionHeader = "X-AgentIDP-Session"

// bearers remembers, per session, the bearer the A2A call for it arrived with: under kagent's
// apiKeyPassthrough that bearer is the model key (the platform sends the session's own LiteLLM
// key), and it never touches the harness's environment.
type bearers struct {
	mu sync.Mutex
	by map[string]string
}

func (b *bearers) set(session, bearer string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.by == nil {
		b.by = map[string]string{}
	}
	b.by[session] = bearer
}

func (b *bearers) get(session string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.by[session]
}

func (b *bearers) drop(session string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.by, session)
}

// modelProxy forwards the harness's model calls to the model kagent configured: the path as the
// harness sent it under the model's root, the configured headers added, and — with
// apiKeyPassthrough — the session's bearer as the Authorization header. Without passthrough
// the harness's own Authorization (a placeholder) is left for kagent's egress gateway to
// replace with the Secret it holds.
// holdsPath is where the platform's guardian lists a session's model calls held for approval
// (the Go SDK's arc.HoldsPath).
const holdsPath = "/agentidp/v1/holds"

func modelProxy(model modelTarget, keys *bearers) (http.Handler, error) {
	root, err := url.Parse(model.Root)
	if err != nil {
		return nil, err
	}
	// The guardian's list of held calls lives at its root, not under the model's path.
	host := &url.URL{Scheme: root.Scheme, Host: root.Host}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			if pr.In.URL.Path == holdsPath {
				pr.SetURL(host)
			} else {
				pr.SetURL(root)
			}
			pr.Out.Host = root.Host
			for k, v := range model.Headers {
				if pr.Out.Header.Get(k) == "" {
					pr.Out.Header.Set(k, v)
				}
			}
			if model.Passthrough {
				if bearer := keys.get(pr.In.Header.Get(sessionHeader)); bearer != "" {
					pr.Out.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(bearer, "Bearer "))
				}
			}
		},
		FlushInterval: -1, // streamed completions pass through as they come
	}, nil
}
