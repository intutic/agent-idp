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
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Where the egress gateway container finds what Config.Vendor does not carry: the agent's CA
// (a kubernetes.io/tls Secret's tls.crt and tls.key) and the vendor's credential.
const (
	EgressCADir          = "/etc/guardian-egress-ca"
	VendorCredentialDir  = "/etc/guardian-vendor"
	VendorCredentialFile = "credential"
)

// VendorCredential is one header a vendor reads its key from: Prefix, then the key.
type VendorCredential struct {
	Header string `json:"header"`
	Prefix string `json:"prefix,omitempty"`
}

// VendorConfig is the vendor whose hosts the egress gateway intercepts (Config.Vendor).
type VendorConfig struct {
	Name        string             `json:"name"`
	Hosts       []string           `json:"hosts"`
	Credentials []VendorCredential `json:"credentials"`
	// Upstream, when set, is where the gateway sends the vendor's traffic (host:port) in place
	// of the intercepted host: a private endpoint, or a test double. UpstreamCAPEM is then the
	// CA it trusts there, in place of the system's.
	Upstream      string `json:"upstream,omitempty"`
	UpstreamCAPEM string `json:"upstreamCAPEM,omitempty"`
	// Placeholder, when set, is the sandbox's stand-in for the key, replaced by the key in any
	// header that carries it and in a JSON body: for a vendor whose credential header is not
	// known. Hosts may then name "*.domain" wildcards too, as every host can.
	Placeholder string `json:"placeholder,omitempty"`
}

// VendorCall is one request the gateway relayed to the vendor, for metering.
type VendorCall struct {
	Vendor, Host, Method string
	// Session is the AgentSession the sandbox named on the request (x-agentidp-session), which
	// the gateway keeps to itself: the vendor never sees the header.
	Session string
	Status  int
	// BytesOut is what the sandbox sent, BytesIn what the vendor answered.
	BytesOut, BytesIn int64
}

// Interceptor terminates TLS for a vendor's hosts with a certificate the agent's CA signs, and
// relays each request to the real host with the vendor's credential in place of the sandbox's
// placeholder. A JSON request goes through Proxy's pipeline — kill switch, breakers, DLP on the
// request and the answer, approval holds, decision logs — and anything else (a gRPC stream, an
// upload) is relayed as it flows, with the kill switch, the credential and metering only: its
// content is not inspected.
type Interceptor struct {
	// CertFile and KeyFile are the agent's CA, CredentialFile the vendor's key. They are read
	// when needed, so a renewed CA or a rotated key reaches a running gateway.
	CertFile, KeyFile, CredentialFile string
	// Proxy is the pipeline JSON requests go through; Configure sets its credentials and client.
	Proxy *Proxy
	// Meter, when set, receives each relayed request.
	Meter func(VendorCall)

	vendor atomic.Pointer[vendorRoute]

	mu     sync.Mutex
	caPEM  []byte
	ca     *x509.Certificate
	caKey  crypto.Signer
	leaves map[string]*tls.Certificate
}

// vendorRoute is the live vendor and the transport to it.
type vendorRoute struct {
	cfg       VendorConfig
	transport *http.Transport
}

// Leaf certificates live a day and are made again when less than an hour is left.
const (
	leafLifetime = 24 * time.Hour
	leafRenewal  = time.Hour
)

// SetConfig takes the vendor from cfg (none turns interception off) and passes cfg to Proxy.
func (i *Interceptor) SetConfig(cfg Config) {
	if i.Proxy != nil {
		i.Proxy.SetConfig(cfg)
	}
	if cfg.Vendor == nil {
		i.vendor.Store(nil)
		return
	}
	route, err := newVendorRoute(*cfg.Vendor)
	if err != nil {
		// The operator renders the config; a CA it got wrong leaves the vendor unreachable
		// rather than reachable with the system's roots.
		route = &vendorRoute{cfg: *cfg.Vendor, transport: &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, err
		}}}
	}
	if old := i.vendor.Swap(route); old != nil {
		old.transport.CloseIdleConnections()
	}
	if i.Proxy != nil {
		i.Proxy.Credentials, i.Proxy.Placeholder = cfg.Vendor.Credentials, cfg.Vendor.Placeholder
		i.Proxy.Credential = i.credential
		i.Proxy.UpstreamClient = &http.Client{Transport: routeTransport{i}}
	}
}

// routeTransport sends through the current vendor route, so a config reload reaches the
// Proxy's client too.
type routeTransport struct{ i *Interceptor }

func (t routeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	route := t.i.vendor.Load()
	if route == nil {
		return nil, errors.New("the vendor was removed from the gateway's config")
	}
	return route.transport.RoundTrip(r)
}

func newVendorRoute(cfg VendorConfig) (*vendorRoute, error) {
	var roots *x509.CertPool
	if cfg.UpstreamCAPEM != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(cfg.UpstreamCAPEM)) {
			return nil, fmt.Errorf("vendor %s: upstreamCAPEM holds no certificate", cfg.Name)
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		// Its own TLS, so an upstream override can name a host the request does not.
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			target := addr
			if cfg.Upstream != "" {
				target = cfg.Upstream
			}
			raw, err := dialer.DialContext(ctx, network, target)
			if err != nil {
				return nil, err
			}
			conn := tls.Client(raw, &tls.Config{
				ServerName: hostOnly(target), RootCAs: roots, MinVersion: tls.VersionTLS12,
				NextProtos: []string{"h2", "http/1.1"},
			})
			if err := conn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			return conn, nil
		},
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &vendorRoute{cfg: cfg, transport: transport}, nil
}

// Intercepts reports whether a CONNECT to hostport is the vendor's, which the gateway then
// serves itself rather than splicing.
func (i *Interceptor) Intercepts(hostport string) bool {
	route := i.vendor.Load()
	if route == nil {
		return false
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil || port != "443" {
		return false
	}
	host = strings.ToLower(host)
	return slices.ContainsFunc(route.cfg.Hosts, func(h string) bool { return matchesFQDN(strings.ToLower(h), host) })
}

// Serve speaks TLS as host on conn, the client's side of a CONNECT tunnel, and relays the
// requests on it until the client hangs up.
func (i *Interceptor) Serve(conn net.Conn, host string) {
	tlsConn := tls.Server(conn, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			// The tunnel was allowed for host: a client naming another inside it gets nothing.
			if hello.ServerName != "" && !strings.EqualFold(hello.ServerName, host) {
				return nil, fmt.Errorf("SNI %q inside a tunnel to %q", hello.ServerName, host)
			}
			return i.leaf(host)
		},
	})
	l := newOneConnListener(tlsConn)
	srv := &http.Server{
		Handler:           i.handler(host),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       5 * time.Minute,
		// The tunnel's one connection has ended: Serve returns.
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed || state == http.StateHijacked {
				l.close()
			}
		},
	}
	_ = srv.Serve(l)
}

func (i *Interceptor) handler(host string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := i.vendor.Load()
		if route == nil {
			http.Error(w, "egress gateway: the vendor was removed from its config", http.StatusBadGateway)
			return
		}
		r.URL.Scheme, r.URL.Host, r.Host = "https", host, host
		session := r.Header.Get(sessionHeader)
		out := &countingBody{ReadCloser: r.Body}
		r.Body = out
		cw := &countingWriter{ResponseWriter: w}
		if isJSON(r.Header.Get("Content-Type")) {
			i.Proxy.ServeHTTP(cw, r)
		} else {
			i.relay(cw, r, host)
		}
		if i.Meter != nil {
			i.Meter(VendorCall{Vendor: route.cfg.Name, Host: host, Method: r.Method, Session: session, Status: cw.status(),
				BytesOut: out.n.Load(), BytesIn: cw.n})
		}
	})
}

// relay streams r to the vendor and its answer back, the credential swapped: the path for
// what the Proxy pipeline cannot read (gRPC, Connect, uploads).
func (i *Interceptor) relay(w http.ResponseWriter, r *http.Request, host string) {
	cfg := i.Proxy.currentConfig()
	if cfg.KillSwitch {
		i.Proxy.audit(AuditEvent{Rule: "killswitch", Verdict: auditKill, Reason: "guardian kill-switch is active", Direction: "request"})
		writeError(w, http.StatusServiceUnavailable, "guardian kill-switch is active")
		return
	}
	header := r.Header.Clone()
	if _, err := i.Proxy.swapVendorCredential(header); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "https", host, host
			maps.Copy(pr.Out.Header, header)
			pr.Out.Header.Del(sessionHeader) // the platform's own
		},
		Transport:     routeTransport{i},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
		},
	}
	rp.ServeHTTP(w, r)
}

func (i *Interceptor) credential() (string, error) {
	b, err := os.ReadFile(i.CredentialFile)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("%s is empty", i.CredentialFile)
	}
	return key, nil
}

// leaf is host's certificate, signed by the agent's CA: made once a day, and again when the CA
// in CertFile changes.
func (i *Interceptor) leaf(host string) (*tls.Certificate, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.loadCA(); err != nil {
		return nil, err
	}
	if c := i.leaves[host]; c != nil && time.Now().Add(leafRenewal).Before(c.Leaf.NotAfter) {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(leafLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, i.ca, &key.PublicKey, i.caKey)
	if err != nil {
		return nil, fmt.Errorf("signing %s: %w", host, err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, i.ca.Raw}, PrivateKey: key, Leaf: leaf}
	i.leaves[host] = c
	return c, nil
}

// loadCA reads the CA when CertFile has changed since the last read, dropping the leaves the
// old one signed.
func (i *Interceptor) loadCA() error {
	certPEM, err := os.ReadFile(i.CertFile)
	if err != nil {
		return fmt.Errorf("reading the egress CA: %w", err)
	}
	if i.ca != nil && bytes.Equal(certPEM, i.caPEM) {
		return nil
	}
	keyPEM, err := os.ReadFile(i.KeyFile)
	if err != nil {
		return fmt.Errorf("reading the egress CA key: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("the egress CA: %w", err)
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || !ca.IsCA {
		return errors.New("the egress CA is not a CA with a signing key")
	}
	i.caPEM, i.ca, i.caKey, i.leaves = certPEM, ca, signer, map[string]*tls.Certificate{}
	return nil
}

func isJSON(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && (mt == "application/json" || strings.HasSuffix(mt, "+json"))
}

// countingBody counts what the sandbox sends.
type countingBody struct {
	io.ReadCloser
	n atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// countingWriter counts what the vendor answers, keeping the writer a Flusher: a streamed
// answer is relayed as it comes.
type countingWriter struct {
	http.ResponseWriter
	n    int64
	code int
}

func (w *countingWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

func (w *countingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *countingWriter) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}

// oneConnListener hands http.Server one connection, then waits until it is closed (the server's
// ConnState says so): Serve then returns, as the tunnel has ended. The connection goes to the
// server as it is, a *tls.Conn, which is what makes the server negotiate h2 on it.
type oneConnListener struct {
	conn   chan net.Conn
	closed chan struct{}
	once   sync.Once
	addr   net.Addr
}

func newOneConnListener(c net.Conn) *oneConnListener {
	l := &oneConnListener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), addr: c.LocalAddr()}
	l.conn <- c
	return l
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) close()         { l.once.Do(func() { close(l.closed) }) }
func (l *oneConnListener) Close() error   { l.close(); return nil }
func (l *oneConnListener) Addr() net.Addr { return l.addr }
