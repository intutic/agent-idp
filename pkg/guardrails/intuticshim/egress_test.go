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
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestMatchesFQDN(t *testing.T) {
	const (
		apiGithub      = "api.github.com"
		githubWildcard = "*.github.com"
	)
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{apiGithub, apiGithub, true},
		{apiGithub, "evil.com", false},
		{githubWildcard, apiGithub, true},
		{githubWildcard, "github.com", false}, // wildcard requires a subdomain, not the bare domain
		{githubWildcard, "api.github.com.evil.com", false},
	}
	for _, tc := range cases {
		if got := matchesFQDN(tc.pattern, tc.host); got != tc.want {
			t.Errorf("matchesFQDN(%q, %q) = %v, want %v", tc.pattern, tc.host, got, tc.want)
		}
	}
}

// newTargetServer starts a bare TCP echo listener standing in for an allowlisted upstream
// (real egress-gateway traffic is opaque TLS bytes the gateway never inspects, so a plain
// echo is enough to prove the tunnel actually relays data end to end).
func newTargetServer(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 4096)
				n, err := conn.Read(buf)
				if err == nil {
					_, _ = conn.Write(buf[:n])
				}
				_ = conn.Close()
			}()
		}
	}()
	return ln
}

func TestEgressGateway_AllowsAndTunnelsAllowlistedTarget(t *testing.T) {
	target := newTargetServer(t)
	targetAddr := target.Addr().String()
	targetHost, _, _ := net.SplitHostPort(targetAddr)

	gw := &EgressGateway{Allow: []string{targetHost}}
	gwServer := httptest.NewServer(gw)
	defer gwServer.Close()

	conn := connectRaw(t, gwServer.URL, targetAddr)
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("reading echoed bytes through the tunnel: %v", err)
	}
	if string(buf[:n]) != "ping" {
		t.Errorf("echoed bytes = %q, want %q", buf[:n], "ping")
	}
}

func TestEgressGateway_DeniesNonAllowlistedTarget(t *testing.T) {
	target := newTargetServer(t)
	targetAddr := target.Addr().String()

	gw := &EgressGateway{Allow: []string{"only-this-host-is-allowed.example"}}
	gwServer := httptest.NewServer(gw)
	defer gwServer.Close()

	resp := issueConnect(t, gwServer.URL, targetAddr)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	if gw.DeniedCount() != 1 {
		t.Errorf("DeniedCount = %d, want 1", gw.DeniedCount())
	}
}

func TestEgressGateway_DefaultPolicyAllow(t *testing.T) {
	target := newTargetServer(t)
	targetAddr := target.Addr().String()

	gw := &EgressGateway{DefaultPolicy: "allow"} // no explicit allowlist entries at all
	gwServer := httptest.NewServer(gw)
	defer gwServer.Close()

	conn := connectRaw(t, gwServer.URL, targetAddr)
	defer func() { _ = conn.Close() }()
}

func TestEgressGateway_RejectsNonConnectMethods(t *testing.T) {
	gw := &EgressGateway{}
	gwServer := httptest.NewServer(gw)
	defer gwServer.Close()

	resp, err := http.Get(gwServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}

// issueConnect issues a CONNECT and returns the HTTP response without assuming success —
// used by the denial-path test, which expects a non-200 status.
func issueConnect(t *testing.T, gatewayURL, target string) *http.Response {
	t.Helper()
	u, err := url.Parse(gatewayURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodConnect, "http://"+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = target
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return resp
}

// connectRaw issues a CONNECT to gatewayURL for target and returns the raw, tunneled
// connection (test-fatal on any error, including a non-200 CONNECT response).
func connectRaw(t *testing.T, gatewayURL, target string) net.Conn {
	t.Helper()
	u, err := url.Parse(gatewayURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodConnect, "http://"+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = target
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}
	return conn
}

func TestEgressGateway_SetConfigSwapsTheLiveAllowlist(t *testing.T) {
	gw := &EgressGateway{Allow: []string{"flag.example.com"}}
	if !gw.allowed("flag.example.com") || gw.allowed("other.example.com") {
		t.Fatal("flag-configured allowlist must apply before any config")
	}
	var cfg Config
	cfg.Egress.Allow = []string{"*.tools.example.com"}
	cfg.Egress.DefaultPolicy = "deny"
	gw.SetConfig(cfg)
	if gw.allowed("flag.example.com") || !gw.allowed("api.tools.example.com") {
		t.Error("the mounted config's allowlist replaces the flags once loaded")
	}
	cfg.Egress.DefaultPolicy = "allow"
	gw.SetConfig(cfg)
	if !gw.allowed("anything.example.org") {
		t.Error("a default-allow policy reaches the gateway on reload")
	}
}
