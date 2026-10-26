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

package intuticshim

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// EgressGateway is guardian's "-mode egress-gateway" handler: a plain HTTP CONNECT forward
// proxy that allowlists the target hostname before splicing the connection through — no TLS
// termination, no MITM. This works without inspecting the TLS ClientHello's SNI at all: the
// CONNECT method's request line already carries the target "host:port" in cleartext by
// design (that's the whole point of CONNECT — the client tells the proxy where to tunnel
// before the TLS handshake even starts), so the allowlist check happens against that,
// before any bytes are relayed.
type EgressGateway struct {
	// Allow lists permitted FQDN patterns (exact hostnames, or "*.example.com" suffix
	// wildcards) — mirrors GuardrailEgressSpec.Allow.
	Allow []string
	// DefaultPolicy is "deny" (default) or "allow" for a target not matched by Allow,
	// mirroring GuardrailEgressSpec.DefaultPolicy.
	DefaultPolicy string
	// DialTimeout bounds connecting to the target. Defaults to 10s when zero.
	DialTimeout time.Duration
	// Interceptor, when set, serves a CONNECT to its vendor's hosts itself (intercept.go): the
	// one case this gateway terminates TLS, with a CA the agent's sandbox trusts for those
	// hosts only. Every other allowed host is spliced through as before.
	Interceptor *Interceptor

	deniedCount atomic.Int64
	// policy, when set (SetConfig), takes precedence over Allow/DefaultPolicy — the live,
	// hot-reloaded allowlist from guardian.yaml.
	policy atomic.Pointer[egressPolicy]
}

type egressPolicy struct {
	allow         []string
	defaultPolicy string
}

// SetConfig swaps the live allowlist to cfg.Egress — called by cmd/guardian's config watcher
// so a GuardrailPolicy edit reaches a running gateway without a rollout. Safe to call
// concurrently with ServeHTTP.
func (g *EgressGateway) SetConfig(cfg Config) {
	g.policy.Store(&egressPolicy{allow: append([]string(nil), cfg.Egress.Allow...), defaultPolicy: cfg.Egress.DefaultPolicy})
}

// ServeHTTP implements http.Handler, handling only CONNECT — any other method is rejected,
// since a gateway with no allowlisted plaintext-HTTP path has no legitimate use for them.
func (g *EgressGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "egress gateway only handles CONNECT", http.StatusMethodNotAllowed)
		return
	}

	host := hostOnly(r.Host)
	if !g.allowed(host) {
		g.deniedCount.Add(1)
		http.Error(w, "egress denied: "+host+" is not in the allowlist", http.StatusForbidden)
		return
	}

	if g.Interceptor != nil && g.Interceptor.Intercepts(r.Host) {
		client, ok := hijackTunnel(w)
		if !ok {
			return
		}
		defer func() { _ = client.Close() }()
		g.Interceptor.Serve(client, host)
		return
	}

	dialTimeout := g.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	defer cancel()

	var dialer net.Dialer
	upstream, err := dialer.DialContext(ctx, "tcp", r.Host)
	if err != nil {
		http.Error(w, "egress gateway: dial failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.Close() }()

	client, ok := hijackTunnel(w)
	if !ok {
		return
	}
	defer func() { _ = client.Close() }()
	splice(client, upstream)
}

// hijackTunnel takes the client's connection from w and tells it the tunnel is open.
func hijackTunnel(w http.ResponseWriter) (net.Conn, bool) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "egress gateway: hijacking not supported", http.StatusInternalServerError)
		return nil, false
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		return nil, false
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		return nil, false
	}
	return client, true
}

// allowed reports whether host matches g.Allow (exact match, or a "*.suffix" wildcard
// entry) — falling back to g.DefaultPolicy ("deny" unless explicitly set to "allow") when
// nothing matches.
func (g *EgressGateway) allowed(host string) bool {
	allow, defaultPolicy := g.Allow, g.DefaultPolicy
	if p := g.policy.Load(); p != nil {
		allow, defaultPolicy = p.allow, p.defaultPolicy
	}
	for _, pattern := range allow {
		if matchesFQDN(pattern, host) {
			return true
		}
	}
	return defaultPolicy == "allow"
}

func matchesFQDN(pattern, host string) bool {
	if pattern == host {
		return true
	}
	suffix, isWildcard := strings.CutPrefix(pattern, "*.")
	return isWildcard && strings.HasSuffix(host, "."+suffix)
}

func hostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport // no port present (shouldn't happen for a well-formed CONNECT target)
	}
	return host
}

// splice relays bytes bidirectionally between client and upstream until either side closes
// — the standard CONNECT-tunnel pattern, carrying opaque (typically TLS) bytes this gateway
// never inspects or terminates.
func splice(client, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
	<-done
}

// DeniedCount reports how many CONNECT attempts this gateway has refused — surfaced as a
// metric/health signal by cmd/guardian.
func (g *EgressGateway) DeniedCount() int64 { return g.deniedCount.Load() }
