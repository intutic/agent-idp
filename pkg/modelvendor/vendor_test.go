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

package modelvendor

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEveryVendorHasHostsAndAKeyHeaderOrThePlaceholder(t *testing.T) {
	for _, name := range Names() {
		v, ok := Lookup(name)
		if !ok || len(v.Hosts) == 0 || (len(v.Credentials) == 0) == !v.Placeholder {
			t.Errorf("vendor %q: hosts %v, credentials %v, placeholder %v: want the key's headers or the placeholder swap",
				name, v.Hosts, v.Credentials, v.Placeholder)
		}
	}
	if _, ok := Lookup("nobody"); ok {
		t.Error("an unknown vendor was found")
	}
}

func TestEndpointsOverrideTheUpstreamNotTheHosts(t *testing.T) {
	eps, err := ParseEndpoints(map[string]string{"anthropic": "upstream: mock.e2e.svc.cluster.local:443\n" +
		"caPEM: |\n  -----BEGIN CERTIFICATE-----\n  x\n  -----END CERTIFICATE-----\n"})
	if err != nil {
		t.Fatal(err)
	}
	ep := eps["anthropic"]
	if ep.Upstream != "mock.e2e.svc.cluster.local:443" || ep.CAPEM == "" {
		t.Fatalf("endpoint %+v", ep)
	}
	if _, err := ParseEndpoints(map[string]string{"nobody": "upstream: x:443"}); err == nil {
		t.Error("an endpoint for an unknown vendor was accepted")
	}
	if _, err := ParseEndpoints(map[string]string{"anthropic": "upstream: no-port"}); err == nil {
		t.Error("an upstream without a port was accepted")
	}
}

func TestTheCAIsConstrainedToTheVendorsHosts(t *testing.T) {
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	certPEM, keyPEM, err := NewCA("team-a/coder", []string{"api.anthropic.com"}, now)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.IsCA || !cert.PermittedDNSDomainsCritical || len(cert.PermittedDNSDomains) != 1 || cert.PermittedDNSDomains[0] != "api.anthropic.com" {
		t.Fatalf("CA %v, constraints %v (critical %v)", cert.IsCA, cert.PermittedDNSDomains, cert.PermittedDNSDomainsCritical)
	}
	if k, _ := pem.Decode(keyPEM); k == nil || k.Type != "EC PRIVATE KEY" {
		t.Fatal("no EC private key")
	}
	for _, c := range []struct {
		at   time.Time
		want bool
	}{{now, false}, {now.Add(330 * 24 * time.Hour), false}, {now.Add(340 * 24 * time.Hour), true}} {
		if got := CANeedsRenewal(certPEM, []string{"api.anthropic.com"}, c.at); got != c.want {
			t.Errorf("renewal at %v = %v, want %v", c.at, got, c.want)
		}
	}
	if !CANeedsRenewal(certPEM, []string{"api.anthropic.com", "api2.example.com"}, now) {
		t.Error("a CA whose hosts changed was kept")
	}
	if !CANeedsRenewal([]byte("junk"), nil, now) {
		t.Error("an unreadable CA was kept")
	}
}

func TestAWildcardHostConstrainsTheCAToItsDomain(t *testing.T) {
	if got := Constraints([]string{"*.cursor.sh", "api2.cursor.sh", "api.example.com"}); !slices.Equal(got, []string{"api.example.com", "cursor.sh"}) {
		t.Errorf("constraints %v", got)
	}
	certPEM, _, err := NewCA("a/b", []string{"*.cursor.sh"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	cert, _ := x509.ParseCertificate(block.Bytes)
	if !slices.Equal(cert.PermittedDNSDomains, []string{"cursor.sh"}) {
		t.Errorf("permitted %v", cert.PermittedDNSDomains)
	}
	if CANeedsRenewal(certPEM, []string{"*.cursor.sh"}, time.Now()) {
		t.Error("a CA for the same hosts was renewed")
	}
}

func TestCursorIsInterceptedUnderCursorShAndSwappedByPlaceholder(t *testing.T) {
	v, ok := Lookup("cursor")
	if !ok || !v.Placeholder || len(v.Credentials) != 0 || v.BaseURL != "" {
		t.Fatalf("cursor %+v", v)
	}
	if got := Constraints(v.Hosts); !slices.Equal(got, []string{"cursor.sh"}) {
		t.Errorf("constraints %v", got)
	}
}

func TestAPlaceholderVendorsImageHoldsThePlaceholder(t *testing.T) {
	// The gateway swaps PlaceholderKey by value: an image whose key is anything else sends the
	// vendor a key it refuses, and the gateway has nothing to swap.
	b, err := os.ReadFile("../../images/harness-cursor/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "CURSOR_API_KEY="+PlaceholderKey+" ") {
		t.Errorf("images/harness-cursor/Dockerfile does not set CURSOR_API_KEY to %q", PlaceholderKey)
	}
}

func TestTheAPIsVendorEnumsAreTheTable(t *testing.T) {
	// ModelVendorSpec.name and HarnessClass capabilities.vendorModels admit exactly the vendors
	// this table knows: a vendor missing from either cannot be named.
	want := "Enum=" + strings.Join(Names(), ";")
	for _, file := range []string{"managedagent_types.go", "harnessclass_types.go"} {
		b, err := os.ReadFile("../../api/v1beta1/" + file)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for line := range strings.SplitSeq(string(b), "\n") {
			if i := strings.Index(line, "Enum=anthropic"); i >= 0 {
				found = true
				if got := strings.TrimSpace(line[i:]); got != want {
					t.Errorf("%s: %s, want %s", file, got, want)
				}
			}
		}
		if !found {
			t.Errorf("%s has no vendor enum", file)
		}
	}
}

func TestDevinIsInterceptedAtItsAPIWithTheKeyAsABearerToken(t *testing.T) {
	v, ok := Lookup("devin")
	if !ok || v.Placeholder || v.BaseURL != "https://api.devin.ai" {
		t.Fatalf("devin %+v", v)
	}
	if !slices.Equal(v.Hosts, []string{"api.devin.ai"}) ||
		!slices.Equal(v.Credentials, []Credential{{Header: "Authorization", Prefix: "Bearer "}}) {
		t.Errorf("devin %+v", v)
	}
}
