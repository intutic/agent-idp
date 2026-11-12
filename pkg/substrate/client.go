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

// Package substrate renders the Agent Substrate objects this operator owns on the kagent 1.0
package substrate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// TargetActorHeader names the actor ("<atespace>/<actor>") a request through the router is for.
const TargetActorHeader = "ate-target-actor"

// The operator's relay to the router: a caller presents a projected service-account token with
// RelayAudience in RelayTokenHeader, and reaches only actors in its own namespace's atespace.
const (
	RelayTokenHeader = "X-Agentidp-Relay-Token"
	RelayAudience    = "agentidp-substrate-relay"
	// APIAudience is the audience of a service-account token ate-api accepts.
	APIAudience = "api.ate-system.svc"
)

// The install's endpoints, and where a client pod mounts its credentials: a podidentity pod
// certificate (its SPIFFE ID is the caller's principal at ate-api and at the router) and the
// servicedns trust bundle both serve under.
const (
	DefaultAPIEndpoint  = "dns:///api.ate-system.svc:443"
	DefaultRouterURL    = "https://atenet-router.ate-system.svc:443"
	PodIdentitySigner   = "podidentity.podcert.ate.dev/identity"
	ServiceDNSSigner    = "servicedns.podcert.ate.dev/identity"
	TrustBundleSelector = "podcert.ate.dev/canarying"
	ClientCertDir       = "/run/substrate-podidentity"
	ClientCertFile      = ClientCertDir + "/credential-bundle.pem"
	CADir               = "/run/substrate-servicedns"
	CAFile              = CADir + "/trust-bundle.pem"
	// APIAccessLabel on a namespace lets its pods through ate-system's NetworkPolicy to ate-api.
	APIAccessLabel = "ate.dev/api-access"
	// Namespace is the install's.
	Namespace = "ate-system"
)

// TLSConfig trusts the bundle at caFile and, when certFile is set, presents the pod certificate
// there (certificate chain and key in one PEM, re-read at each handshake, since pod certificates
// rotate).
// shortcut: the trust bundle is read once; a rotated servicedns CA needs a restart, until a client
// sees one rotate.
func TLSConfig(certFile, caFile string) (*tls.Config, error) {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading Substrate's trust bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("substrate's trust bundle holds no certificate")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if certFile != "" {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(certFile, certFile)
			if err != nil {
				return nil, fmt.Errorf("reading the pod certificate: %w", err)
			}
			return &cert, nil
		}
	}
	return cfg, nil
}

// Dial opens ate-api's Control service at endpoint with cfg; with tokenFile set, each call also
// carries the service-account token there (audience APIAudience), re-read since it rotates.
func Dial(endpoint string, cfg *tls.Config, tokenFile string) (ateapipb.ControlClient, *grpc.ClientConn, error) {
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(cfg))}
	if tokenFile != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(fileToken(tokenFile)))
	}
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return nil, nil, err
	}
	return ateapipb.NewControlClient(conn), conn, nil
}

type fileToken string

func (f fileToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	raw, err := os.ReadFile(string(f))
	if err != nil {
		return nil, fmt.Errorf("reading the service-account token: %w", err)
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(raw))}, nil
}

func (fileToken) RequireTransportSecurity() bool { return true }

// RouterClient is an HTTP client for the router with cfg. It sets no overall timeout: a
// command's own deadline bounds each call.
func RouterClient(cfg *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = cfg
	return &http.Client{Transport: tr}
}
