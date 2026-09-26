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

package apiserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// OIDCConfig lets the API accept ID tokens from an OpenID Connect provider — the chart's bundled
// Dex, or any issuer a deployment names — besides Kubernetes tokens. The API verifies them
// itself (signature, issuer, audience, expiry) rather than relying on the kube-apiserver to
// trust the issuer, which a managed control plane such as GKE's does not allow; the verified
// identity is then impersonated exactly like a TokenReview'd one, so RBAC still decides.
type OIDCConfig struct {
	// IssuerURL is the issuer the tokens carry: the URL browsers reach the provider at.
	IssuerURL string
	// ClientID is the audience the tokens must carry (the console's client).
	ClientID string
	// JWKSURL is where the signing keys are fetched from — the provider's in-cluster address,
	// so the API never needs to reach its own external URL. Empty discovers them from IssuerURL.
	JWKSURL string
	// UsernameClaim (default "email") and GroupsClaim (default "groups") name the claims that
	// become the impersonated user and groups.
	UsernameClaim, GroupsClaim string
	// UsernamePrefix and GroupsPrefix (default "oidc:") keep an OIDC identity from ever being
	// taken for a Kubernetes user, group or ServiceAccount of the same name — the guard the
	// kube-apiserver's --oidc-username-prefix exists for.
	UsernamePrefix, GroupsPrefix string
}

func (c *OIDCConfig) usernameClaim() string {
	if c.UsernameClaim == "" {
		return "email"
	}
	return c.UsernameClaim
}

func (c *OIDCConfig) groupsClaim() string {
	if c.GroupsClaim == "" {
		return "groups"
	}
	return c.GroupsClaim
}

// oidcVerifier builds the verifier once. Its key set fetches and caches keys for the server's
// lifetime, so it gets a context of its own rather than a request's.
func (s *Server) oidcVerifier() (*oidc.IDTokenVerifier, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verifier != nil {
		return s.verifier, nil
	}
	cfg := &oidc.Config{ClientID: s.OIDC.ClientID}
	ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: 10 * time.Second})
	if s.OIDC.JWKSURL != "" {
		s.verifier = oidc.NewVerifier(s.OIDC.IssuerURL, oidc.NewRemoteKeySet(ctx, s.OIDC.JWKSURL), cfg)
		return s.verifier, nil
	}
	provider, err := oidc.NewProvider(ctx, s.OIDC.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("discovering OIDC issuer %s: %w", s.OIDC.IssuerURL, err)
	}
	s.verifier = provider.Verifier(cfg)
	return s.verifier, nil
}

// fromOIDCIssuer reports whether token is a JWT naming the configured issuer — read without
// verifying, only to route it: verification follows, and anything else goes to TokenReview.
func (s *Server) fromOIDCIssuer(token string) bool {
	if s.OIDC == nil || s.OIDC.IssuerURL == "" {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	return json.Unmarshal(payload, &claims) == nil && claims.Issuer == s.OIDC.IssuerURL
}

// authenticateOIDC verifies an ID token and maps it to the user the API impersonates, and when
// the token stops being valid.
func (s *Server) authenticateOIDC(ctx context.Context, token string) (*User, time.Time, error) {
	verifier, err := s.oidcVerifier()
	if err != nil {
		return nil, time.Time{}, err
	}
	idToken, err := verifier.Verify(ctx, token)
	if err != nil {
		return nil, time.Time{}, err
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, time.Time{}, err
	}
	name, _ := claims[s.OIDC.usernameClaim()].(string)
	if name == "" {
		return nil, time.Time{}, fmt.Errorf("the token has no %q claim", s.OIDC.usernameClaim())
	}
	// An address the provider has not verified names nobody in particular.
	if s.OIDC.usernameClaim() == "email" {
		if verified, ok := claims["email_verified"].(bool); ok && !verified {
			return nil, time.Time{}, errors.New("the token's email is not verified")
		}
	}
	u := &User{Name: s.OIDC.UsernamePrefix + name}
	if groups, ok := claims[s.OIDC.groupsClaim()].([]any); ok {
		for _, g := range groups {
			if g, ok := g.(string); ok && g != "" {
				u.Groups = append(u.Groups, s.OIDC.GroupsPrefix+g)
			}
		}
	}
	return u, idToken.Expiry, nil
}

// handleAuthConfig tells the console which provider to sign in with; 404 when there is none.
func (s *Server) handleAuthConfig(w http.ResponseWriter, _ *http.Request) {
	if s.OIDC == nil || s.OIDC.IssuerURL == "" {
		writeError(w, http.StatusNotFound, "OIDC sign-in is not configured; paste a Kubernetes token")
		return
	}
	writeJSON(w, map[string]string{"issuerURL": s.OIDC.IssuerURL, "clientID": s.OIDC.ClientID})
}

// dexProxy serves the chart's bundled Dex under /dex/ on the API's own origin, so one
// port-forward or ingress carries the console, the API and the sign-in pages, with no CORS.
func dexProxy(target string) (http.Handler, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	return httputil.NewSingleHostReverseProxy(u), nil
}
