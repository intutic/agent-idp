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
	"encoding/json"
	"fmt"

	"k8s.io/client-go/rest"

	"github.com/intutic/agent-idp/pkg/gateway"
)

// +kubebuilder:rbac:urls=/.well-known/openid-configuration,verbs=get

// Inbound authentication settings (P7), read from the operator's environment. The chart sets
// them from agentgateway.inboundAuth:
//
//	GATEWAY_INBOUND_AUTH               "jwt" requires a caller's JWT on every agent's A2A route;
//	                                   "none" (devMode only) leaves the routes open.
//	GATEWAY_AUTH_KUBERNETES_JWKS_URL   where the gateway fetches this cluster's service-account
//	                                   signing keys (the ext-proc's relay); set, workloads'
//	                                   projected service-account tokens are accepted, their
//	                                   issuer discovered from the API server.
//	GATEWAY_AUTH_AUDIENCE              the audience those tokens are requested for.
//	GATEWAY_AUTH_PROVIDERS             further issuers, a JSON list of gateway.JWTProvider
//	                                   (the chart's Dex, an organization's own OIDC provider).
const (
	InboundAuthJWT  = "jwt"
	InboundAuthNone = "none"
)

// InboundAuthProviders reads the issuers callers' tokens are accepted from. None means the
// routes are open (mode none, or unset); mode jwt with no issuer is a configuration error, never
// an open gateway. issuer discovers this cluster's service-account issuer.
func InboundAuthProviders(getenv func(string) string, issuer func() (string, error)) ([]gateway.JWTProvider, error) {
	switch mode := getenv("GATEWAY_INBOUND_AUTH"); mode {
	case "", InboundAuthNone:
		return nil, nil
	case InboundAuthJWT:
	default:
		return nil, fmt.Errorf("GATEWAY_INBOUND_AUTH %q: want %q or %q", mode, InboundAuthJWT, InboundAuthNone)
	}
	var providers []gateway.JWTProvider
	if url := getenv("GATEWAY_AUTH_KUBERNETES_JWKS_URL"); url != "" {
		iss, err := issuer()
		if err != nil {
			return nil, fmt.Errorf("discovering the cluster's service-account issuer: %w", err)
		}
		audience := getenv("GATEWAY_AUTH_AUDIENCE")
		if audience == "" {
			audience = gateway.DefaultAudience
		}
		providers = append(providers, gateway.JWTProvider{Issuer: iss, Audiences: []string{audience}, JWKSURL: url})
	}
	if raw := getenv("GATEWAY_AUTH_PROVIDERS"); raw != "" {
		var more []gateway.JWTProvider
		if err := json.Unmarshal([]byte(raw), &more); err != nil {
			return nil, fmt.Errorf("GATEWAY_AUTH_PROVIDERS: %w", err)
		}
		providers = append(providers, more...)
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("GATEWAY_INBOUND_AUTH=jwt with no issuer: set GATEWAY_AUTH_KUBERNETES_JWKS_URL or GATEWAY_AUTH_PROVIDERS")
	}
	for _, p := range providers {
		if p.Issuer == "" || p.JWKSURL == "" || len(p.Audiences) == 0 {
			return nil, fmt.Errorf("inbound auth provider %q needs an issuer, audiences and a JWKS URL", p.Issuer)
		}
	}
	return providers, nil
}

// ServiceAccountIssuer reads the cluster's service-account token issuer from the API server's
// OpenID discovery document (the iss every projected token carries).
func ServiceAccountIssuer(ctx context.Context, c rest.Interface) (string, error) {
	raw, err := c.Get().AbsPath("/.well-known/openid-configuration").DoRaw(ctx)
	if err != nil {
		return "", err
	}
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("decoding the OpenID configuration: %w", err)
	}
	if doc.Issuer == "" {
		return "", fmt.Errorf("the OpenID configuration names no issuer")
	}
	return doc.Issuer, nil
}
