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

package sandboxserver

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Audience is the audience a caller's projected service-account token is requested for.
const Audience = "agentidp-sandbox"

// TokenVerifier verifies a caller's projected service-account token and answers its subject
// ("system:serviceaccount:<namespace>:<name>").
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (subject string, err error)
}

// OIDCVerifier verifies service-account tokens against the cluster's own issuer (its JWKS, read
// through the API server), for Audience.
type OIDCVerifier struct{ Verifier *oidc.IDTokenVerifier }

// Verify implements TokenVerifier.
func (v OIDCVerifier) Verify(ctx context.Context, token string) (string, error) {
	t, err := v.Verifier.Verify(ctx, token)
	if err != nil {
		return "", err
	}
	return t.Subject, nil
}

// Authenticator decides who may call the service. With nothing configured, every request that
// reaches it is served: its NetworkPolicy, which admits only the callers' namespaces, is then the
// only gate (TrueForge 0.180.0 sends no credential). With API keys or service accounts configured,
// a request must carry one of the keys, or a token of one of the accounts, as its bearer.
type Authenticator struct {
	APIKeys []string
	// ServiceAccounts are the accepted subjects, "system:serviceaccount:<namespace>:<name>".
	ServiceAccounts map[string]bool
	Tokens          TokenVerifier
}

// Required says whether a caller must present a credential.
func (a *Authenticator) Required() bool {
	return a != nil && (len(a.APIKeys) > 0 || len(a.ServiceAccounts) > 0)
}

func (a *Authenticator) allowed(ctx context.Context, bearer string) bool {
	for _, k := range a.APIKeys {
		if k != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(k)) == 1 {
			return true
		}
	}
	if a.Tokens == nil || len(a.ServiceAccounts) == 0 {
		return false
	}
	sub, err := a.Tokens.Verify(ctx, bearer)
	return err == nil && a.ServiceAccounts[sub]
}

// Wrap refuses a request without an accepted credential when one is required.
func (a *Authenticator) Wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.Required() {
			bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || bearer == "" || !a.allowed(r.Context(), bearer) {
				fail(w, http.StatusUnauthorized, "a sandbox service credential is required")
				return
			}
		}
		next(w, r)
	}
}
