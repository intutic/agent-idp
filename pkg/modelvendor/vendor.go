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

// Package modelvendor is the table of model vendors whose hosted models an agent can call
// (ManagedAgent.spec.model.backend Vendor), and the certificate authority each such agent's
// egress gateway signs the vendor's hosts with.
//
// A vendor's CLI talks to the vendor's own hosts in the vendor's own protocol, so the platform's
// model router cannot stand in the middle. The agent's egress gateway does instead: the sandbox
// trusts a CA of the agent's own, the gateway terminates TLS for the vendor's hosts with it and
// re-originates to the real host, swapping the sandbox's placeholder for the credential only the
// gateway holds.
package modelvendor

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Credential is one header a vendor's clients put the API key in, and its form: Prefix then
// the key ("Bearer " for Authorization, "" for a bare key header).
type Credential struct {
	Header string `json:"header"`
	Prefix string `json:"prefix,omitempty"`
}

// Vendor is one vendor's entry.
type Vendor struct {
	Name string
	// Hosts are the vendor's API hosts: the gateway intercepts these and only these.
	Hosts []string
	// Credentials are the headers the vendor reads its key from. The gateway sets the first on
	// every request and replaces any other the request carries.
	Credentials []Credential
	// BaseURL is the vendor's API a harness that calls it gets as AGENTIDP_MODEL_BASE_URL: its
	// OpenAI-compatible API when it has one (Anthropic's), else its own (Devin's).
	BaseURL string
	// Placeholder says the vendor's credential header is not known: the sandbox's key is
	// PlaceholderKey, which the gateway replaces wherever a request carries it.
	Placeholder bool
}

// PlaceholderKey is what a vendor's CLI holds as its key when the gateway swaps the key by value
// (Vendor.Placeholder): a class sets its CLI's key variable to it.
const PlaceholderKey = "agentidp-vendor-key-held-by-the-egress-gateway"

var table = map[string]Vendor{
	// Anthropic's API (and its OpenAI SDK compatibility at /v1) reads x-api-key, and Authorization
	// as a Bearer token on its OpenAI-compatible endpoints.
	"anthropic": {
		Name:        "anthropic",
		Hosts:       []string{"api.anthropic.com"},
		Credentials: []Credential{{Header: "X-Api-Key"}, {Header: "Authorization", Prefix: "Bearer "}},
		BaseURL:     "https://api.anthropic.com/v1",
	},
	// Devin's API (v3, docs.devin.ai/api-reference): a service user's key as a Bearer token.
	"devin": {
		Name:        "devin",
		Hosts:       []string{"api.devin.ai"},
		Credentials: []Credential{{Header: "Authorization", Prefix: "Bearer "}},
		BaseURL:     "https://api.devin.ai",
	},
	// Cursor's agent CLI: its API and sign-in hosts are all under cursor.sh (Cursor's published
	// network configuration, cursor.com/docs/enterprise/network-configuration). How its key goes
	// on the wire is not documented, so the gateway swaps the sandbox's placeholder wherever a
	// request carries it.
	"cursor": {
		Name:        "cursor",
		Hosts:       []string{"*.cursor.sh"},
		Placeholder: true,
	},
}

// Lookup returns the named vendor.
func Lookup(name string) (Vendor, bool) {
	v, ok := table[name]
	return v, ok
}

// Names are the vendors in the table, sorted.
func Names() []string {
	return slices.Sorted(maps.Keys(table))
}

// Endpoint replaces where the gateway sends a vendor's traffic, not which hosts it intercepts: a
// private endpoint for the vendor's API (a regional or VPC one), or a test double. Upstream is a
// host:port; CAPEM, when set, is the CA the gateway trusts for it in place of the system's.
type Endpoint struct {
	Upstream string `json:"upstream"`
	CAPEM    string `json:"caPEM,omitempty"`
}

// EndpointsConfigMap is the ConfigMap in the operator's namespace whose data overrides vendors'
// endpoints: one key per vendor, each an Endpoint in YAML (chart value vendors.endpoints).
const EndpointsConfigMap = "agentidp-vendor-endpoints"

// ParseEndpoints reads EndpointsConfigMap's data.
func ParseEndpoints(data map[string]string) (map[string]Endpoint, error) {
	out := map[string]Endpoint{}
	for name, raw := range data {
		if _, ok := table[name]; !ok {
			return nil, fmt.Errorf("vendor endpoint %q: no such vendor (%v)", name, Names())
		}
		var ep Endpoint
		if err := yaml.UnmarshalStrict([]byte(raw), &ep); err != nil {
			return nil, fmt.Errorf("vendor endpoint %q: %w", name, err)
		}
		if _, _, err := net.SplitHostPort(ep.Upstream); err != nil {
			return nil, fmt.Errorf("vendor endpoint %q: upstream %q is not a host:port", name, ep.Upstream)
		}
		out[name] = ep
	}
	return out, nil
}

// CA lifetime: a year, renewed when less than a month is left (the gateway re-reads its mounted
// Secret, so a renewal reaches it without a restart).
const (
	caLifetime = 365 * 24 * time.Hour
	caRenewal  = 30 * 24 * time.Hour
)

// Constraints are the DNS name constraints a CA for hosts carries: each host, a "*.domain"
// wildcard as its domain (a permitted domain covers its subdomains), and nothing a domain
// already covers. Sorted.
func Constraints(hosts []string) []string {
	domains := map[string]bool{}
	for _, h := range hosts {
		if d, ok := strings.CutPrefix(h, "*."); ok {
			domains[d] = true
		}
	}
	var out []string
	for _, h := range hosts {
		h = strings.TrimPrefix(h, "*.")
		covered := false
		for d := range domains {
			if h != d && strings.HasSuffix(h, "."+d) {
				covered = true
			}
		}
		if !covered && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

// NewCA mints an agent's CA: ECDSA P-256, name-constrained to hosts (Constraints), so the
// certificate the sandbox trusts can vouch for the vendor's hosts and nothing else, whoever
// holds its key.
func NewCA(agent string, hosts []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{Organization: []string{"Agent-IDP"}, CommonName: "egress CA for " + agent},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(caLifetime),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         Constraints(hosts),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

// CANeedsRenewal reports whether certPEM must be minted again: unreadable, near its end, or
// constrained to other hosts than the vendor's now.
func CANeedsRenewal(certPEM []byte, hosts []string, now time.Time) bool {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return true
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return true
	}
	return now.Add(caRenewal).After(cert.NotAfter) || !slices.Equal(cert.PermittedDNSDomains, Constraints(hosts))
}
