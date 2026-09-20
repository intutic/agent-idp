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

package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
)

func TestParseAuthorizedIDs(t *testing.T) {
	for _, raw := range []string{"", " , ", "not-a-spiffe-id", "spiffe://agentidp.dev/ok,https://nope"} {
		if _, err := parseAuthorizedIDs(raw); err == nil {
			t.Errorf("parseAuthorizedIDs(%q): want error, got nil", raw)
		}
	}
	if _, err := parseAuthorizedIDs("spiffe://agentidp.dev/a, spiffe://agentidp.dev/b"); err != nil {
		t.Errorf("parseAuthorizedIDs(valid list): %v", err)
	}
}

// testCA is a throwaway in-memory SPIFFE trust domain CA, standing in for SPIRE so the real
// tlsconfig handshake policy (not a mock of it) is what these tests exercise.
type testCA struct {
	td   spiffeid.TrustDomain
	cert *x509.Certificate
	key  crypto.Signer
}

func newTestCA(t *testing.T, td string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		URIs:                  []*url.URL{{Scheme: "spiffe", Host: td}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{td: spiffeid.RequireTrustDomainFromString(td), cert: cert, key: key}
}

func (ca *testCA) svid(t *testing.T, id string) *x509svid.SVID {
	t.Helper()
	parsed := spiffeid.RequireFromString(id)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{parsed.URL()},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &x509svid.SVID{ID: parsed, Certificates: []*x509.Certificate{cert}, PrivateKey: key}
}

// TestMTLSListenerAuthorizesOnlyListedIDs drives a real TLS handshake against the exact
// server config main builds: the listed gateway identity gets through, a different workload
// in the same trust domain and a certificate-less client do not.
func TestMTLSListenerAuthorizesOnlyListedIDs(t *testing.T) {
	const gatewayID = "spiffe://agentidp.dev/ns/agentidp-system/sa/agentidp-gateway"
	ca := newTestCA(t, "agentidp.dev")
	bundle := x509bundle.FromX509Authorities(ca.td, []*x509.Certificate{ca.cert})
	serverSVID := ca.svid(t, "spiffe://agentidp.dev/ns/agentidp-system/sa/memory-mcp")

	authorizer, err := parseAuthorizedIDs(gatewayID)
	if err != nil {
		t.Fatal(err)
	}
	// A plain http.Server over a real listener, not httptest.StartTLS: StartTLS injects its
	// own static certificate, which silently shadows the SVID-backed GetCertificate callback.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		ErrorLog:  log.New(io.Discard, "", 0),
		TLSConfig: tlsconfig.MTLSServerConfig(serverSVID, bundle, authorizer),
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer func() { _ = srv.Close() }()

	call := func(clientTLS *tls.Config) error {
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}, Timeout: 5 * time.Second}
		resp, err := c.Get("https://" + ln.Addr().String())
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		return nil
	}
	serverAuth := tlsconfig.AuthorizeID(serverSVID.ID)

	if err := call(tlsconfig.MTLSClientConfig(ca.svid(t, gatewayID), bundle, serverAuth)); err != nil {
		t.Errorf("gateway identity: want success, got %v", err)
	}
	otherWorkload := ca.svid(t, "spiffe://agentidp.dev/ns/tenant-a/sa/default")
	if err := call(tlsconfig.MTLSClientConfig(otherWorkload, bundle, serverAuth)); err == nil {
		t.Error("non-gateway identity in the same trust domain: want handshake failure, got success")
	}
	if err := call(tlsconfig.TLSClientConfig(bundle, serverAuth)); err == nil {
		t.Error("client with no certificate: want handshake failure, got success")
	}
}
