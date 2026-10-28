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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/intutic/agent-idp/pkg/modelvendor"
)

const vendorHost = "api.anthropic.com"

// interceptFixture is a fake vendor (TLS, h2) behind an egress gateway that intercepts
// vendorHost for it, and a client that trusts only the agent's CA, as a sandbox does.
type interceptFixture struct {
	gateway *EgressGateway
	ic      *Interceptor
	client  *http.Client
	keyFile string
	cfg     Config

	mu    sync.Mutex
	seen  []*http.Request
	body  []string
	calls []VendorCall
}

func newInterceptFixture(t *testing.T, configure func(*Config)) *interceptFixture {
	t.Helper()
	f := &interceptFixture{}
	vendor := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen, f.body = append(f.seen, r.Clone(r.Context())), append(f.body, string(b))
		f.mu.Unlock()
		w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
		_, _ = w.Write([]byte(`{"proto":` + map[bool]string{true: `"h2"`, false: `"h1"`}[r.ProtoMajor == 2] + `}`))
	}))
	vendor.EnableHTTP2 = true
	vendor.StartTLS()
	t.Cleanup(vendor.Close)

	dir := t.TempDir()
	caPEM, caKey, err := modelvendor.NewCA("ns/agent", []string{vendorHost}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	f.keyFile = write("credential", []byte("real-vendor-key\n"))
	f.ic = &Interceptor{
		CertFile: write("tls.crt", caPEM), KeyFile: write("tls.key", caKey), CredentialFile: f.keyFile,
		Meter: func(c VendorCall) { f.mu.Lock(); f.calls = append(f.calls, c); f.mu.Unlock() },
	}
	f.cfg.Egress.Allow = []string{vendorHost, "other.example.com"}
	f.cfg.DLP.Secrets = true
	f.cfg.DLP.Action = DLPActionRedact
	f.cfg.Vendor = &VendorConfig{
		Name: "anthropic", Hosts: []string{vendorHost},
		Credentials:   []VendorCredential{{Header: "X-Api-Key"}, {Header: "Authorization", Prefix: "Bearer "}},
		Upstream:      vendor.Listener.Addr().String(),
		UpstreamCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: vendor.Certificate().Raw})),
	}
	if configure != nil {
		configure(&f.cfg)
	}
	f.ic.Proxy = NewProxy("", "", f.cfg)
	f.ic.SetConfig(f.cfg)
	f.gateway = &EgressGateway{Interceptor: f.ic}
	f.gateway.SetConfig(f.cfg)
	gw := httptest.NewServer(f.gateway)
	t.Cleanup(gw.Close)

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	proxyURL, _ := url.Parse(gw.URL)
	f.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true,
	}}
	return f
}

func (f *interceptFixture) post(t *testing.T, contentType, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "https://"+vendorHost+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer placeholder")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func (f *interceptFixture) last() (*http.Request, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		return nil, ""
	}
	return f.seen[len(f.seen)-1], f.body[len(f.body)-1]
}

func TestInterceptSwapsTheCredentialAndRedactsAJSONBody(t *testing.T) {
	f := newInterceptFixture(t, nil)
	resp, _ := f.post(t, "application/json", `{"messages":[{"role":"user","content":"my key AKIAABCDEFGHIJKLMNOP"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	seen, body := f.last()
	if seen == nil {
		t.Fatal("the vendor saw nothing")
	}
	if got := seen.Header.Get("X-Api-Key"); got != "real-vendor-key" {
		t.Errorf("x-api-key = %q, want the gateway's key", got)
	}
	if got := seen.Header.Get("Authorization"); got != "Bearer real-vendor-key" {
		t.Errorf("authorization = %q: the placeholder was not replaced", got)
	}
	if strings.Contains(body, "AKIA") || !strings.Contains(body, "[REDACTED:aws-access-key-id]") {
		t.Errorf("the vendor got %s", body)
	}
	if seen.Host != vendorHost {
		t.Errorf("host = %q, want %q", seen.Host, vendorHost)
	}
	var meta map[string]any
	_ = json.Unmarshal([]byte(body), &meta)
	if _, ok := meta["metadata"]; ok {
		t.Error("session metadata was added to a vendor's body")
	}
}

func TestInterceptStreamsWhatItCannotReadOverH2(t *testing.T) {
	f := newInterceptFixture(t, nil)
	resp, answer := f.post(t, "application/grpc", "frame-bytes")
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("status %d over HTTP/%d", resp.StatusCode, resp.ProtoMajor)
	}
	if !strings.Contains(answer, `"h2"`) {
		t.Errorf("the vendor was reached over %s, want h2", answer)
	}
	seen, body := f.last()
	if seen.Header.Get("X-Api-Key") != "real-vendor-key" || body != "frame-bytes" {
		t.Errorf("vendor saw key %q, body %q", seen.Header.Get("X-Api-Key"), body)
	}
	calls := f.meteredAtLeast(t, 1)
	if len(calls) != 1 || calls[0].BytesOut != int64(len("frame-bytes")) || calls[0].BytesIn == 0 || calls[0].Vendor != "anthropic" {
		t.Errorf("metered %+v", calls)
	}
}

func TestInterceptHonoursTheKillSwitchOnBothPaths(t *testing.T) {
	f := newInterceptFixture(t, func(c *Config) { c.KillSwitch = true })
	for _, ct := range []string{"application/json", "application/grpc"} {
		if resp, _ := f.post(t, ct, "{}"); resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", ct, resp.StatusCode)
		}
	}
	if seen, _ := f.last(); seen != nil {
		t.Error("the vendor was reached under the kill switch")
	}
}

func TestInterceptPicksUpARotatedKey(t *testing.T) {
	f := newInterceptFixture(t, nil)
	if err := os.WriteFile(f.keyFile, []byte("rotated-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.post(t, "application/json", "{}")
	if seen, _ := f.last(); seen.Header.Get("X-Api-Key") != "rotated-key" {
		t.Errorf("x-api-key = %q after rotation", seen.Header.Get("X-Api-Key"))
	}
}

func TestOnlyTheVendorsHostsOn443AreIntercepted(t *testing.T) {
	f := newInterceptFixture(t, nil)
	for hostport, want := range map[string]bool{
		vendorHost + ":443": true, "API.ANTHROPIC.COM:443": true, vendorHost + ":8443": false, "other.example.com:443": false,
	} {
		if got := f.ic.Intercepts(hostport); got != want {
			t.Errorf("Intercepts(%s) = %v, want %v", hostport, got, want)
		}
	}
	f.ic.SetConfig(Config{})
	if f.ic.Intercepts(vendorHost + ":443") {
		t.Error("still intercepting after the vendor left the config")
	}
}

func TestTheCAsNameConstraintsHoldForOtherHosts(t *testing.T) {
	// A leaf for a host outside the CA's constraints does not verify, even if the gateway
	// were made to sign one: the sandbox's trust is the vendor's hosts only.
	f := newInterceptFixture(t, nil)
	f.ic.mu.Lock()
	err := f.ic.loadCA()
	f.ic.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.ic.leaf("evil.example.com")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(f.ic.ca)
	if _, err := c.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "evil.example.com"}); err == nil {
		t.Error("a leaf outside the name constraints verified")
	}
	good, _ := f.ic.leaf(vendorHost)
	if _, err := good.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: vendorHost}); err != nil {
		t.Errorf("the vendor's leaf does not verify: %v", err)
	}
}

func TestInterceptMatchesAWildcardVendorHost(t *testing.T) {
	f := newInterceptFixture(t, func(c *Config) { c.Vendor.Hosts = []string{"*.anthropic.com"} })
	for hostport, want := range map[string]bool{
		vendorHost + ":443": true, "a.b.anthropic.com:443": true, "anthropic.com:443": false, "evilanthropic.com:443": false,
	} {
		if got := f.ic.Intercepts(hostport); got != want {
			t.Errorf("Intercepts(%s) = %v, want %v", hostport, got, want)
		}
	}
}

func TestInterceptSwapsThePlaceholderWhereverItIs(t *testing.T) {
	// A vendor whose key header is not known: the sandbox's placeholder is replaced in any
	// header that carries it, in its own form, and in a JSON body.
	f := newInterceptFixture(t, func(c *Config) {
		c.Vendor.Credentials = nil
		c.Vendor.Placeholder = "agentidp-placeholder-key"
	})
	req, _ := http.NewRequest(http.MethodPost, "https://"+vendorHost+"/auth/exchange",
		strings.NewReader(`{"apiKey":"agentidp-placeholder-key"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Cursor-Key", "Key agentidp-placeholder-key")
	req.Header.Set("X-Other", "kept")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	seen, body := f.last()
	if seen.Header.Get("X-Cursor-Key") != "Key real-vendor-key" || seen.Header.Get("X-Other") != "kept" {
		t.Errorf("headers %v", seen.Header)
	}
	if body != `{"apiKey":"real-vendor-key"}` {
		t.Errorf("body %s", body)
	}
	if seen.Header.Get("X-Api-Key") != "" {
		t.Error("a header the request did not send was set")
	}
}

func TestTheSessionIsMeteredAndKeptFromTheVendor(t *testing.T) {
	f := newInterceptFixture(t, nil)
	for _, ct := range []string{"application/json", "application/grpc"} {
		req, _ := http.NewRequest(http.MethodPost, "https://"+vendorHost+"/v1/sessions/s/events", strings.NewReader("{}"))
		req.Header.Set("Content-Type", ct)
		req.Header.Set(sessionHeader, "sess-42")
		resp, err := f.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if seen, _ := f.last(); seen.Header.Get(sessionHeader) != "" {
			t.Errorf("%s: the vendor got the platform's session header", ct)
		}
	}
	calls := f.meteredAtLeast(t, 2) // metered once the answer is written: after the client has it
	if len(calls) != 2 || calls[0].Session != "sess-42" || calls[1].Session != "sess-42" {
		t.Errorf("metered %+v", calls)
	}
}

// meteredAtLeast waits up to five seconds (a loaded runner under -race) for n metered calls and answers them all.
func (f *interceptFixture) meteredAtLeast(t *testing.T, n int) []VendorCall {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		calls := slices.Clone(f.calls)
		f.mu.Unlock()
		if len(calls) >= n || time.Now().After(deadline) {
			return calls
		}
	}
}
