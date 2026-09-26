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
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

const testIssuer = "https://console.example/dex"

// testProvider is an OIDC provider in a box: a key set served over HTTP and a signer.
type testProvider struct {
	keys   *httptest.Server
	signer jose.Signer
	key    *rsa.PrivateKey
}

func newTestProvider(t interface{ Fatalf(string, ...any) }) *testProvider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	jwk := jose.JSONWebKey{Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	}))
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return &testProvider{keys: keys, signer: signer, key: key}
}

// token signs claims over sensible defaults (the test issuer, the console audience, an hour).
func (p *testProvider) token(t interface{ Fatalf(string, ...any) }, overrides map[string]any) string {
	claims := map[string]any{
		"iss": testIssuer, "aud": "agentidp-console", "sub": "alice", "email": "alice@example.com", "email_verified": true,
		"groups": []string{"platform"}, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range overrides {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	payload, _ := json.Marshal(claims)
	sig, err := p.signer.Sign(payload)
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	out, err := sig.CompactSerialize()
	if err != nil {
		t.Fatalf("serializing: %v", err)
	}
	return out
}

func (p *testProvider) config() *OIDCConfig {
	return &OIDCConfig{IssuerURL: testIssuer, ClientID: "agentidp-console", JWKSURL: p.keys.URL,
		UsernamePrefix: "oidc:", GroupsPrefix: "oidc:"}
}

func TestAuthenticate_OIDC(t *testing.T) {
	p := newTestProvider(t)
	defer p.keys.Close()
	s := &Server{OIDC: p.config(), Authenticate: func(context.Context, string) (*User, error) {
		return &User{Name: "via-tokenreview"}, nil
	}}
	ctx := context.Background()

	u, err := s.authenticate(ctx, p.token(t, nil))
	if err != nil {
		t.Fatalf("a good token: %v", err)
	}
	if u.Name != "oidc:alice@example.com" || len(u.Groups) != 1 || u.Groups[0] != "oidc:platform" {
		t.Errorf("user = %+v, want oidc:alice@example.com in oidc:platform", u)
	}

	other := newTestProvider(t)
	defer other.keys.Close()
	for name, token := range map[string]string{
		"another audience":   p.token(t, map[string]any{"aud": "someone-else"}),
		"expired":            p.token(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}),
		"unverified email":   p.token(t, map[string]any{"email_verified": false}),
		"no email":           p.token(t, map[string]any{"email": nil}),
		"another signer":     other.token(t, nil),
		"tampered signature": p.token(t, nil)[:len(p.token(t, nil))-4] + "AAAA",
	} {
		if u, err := s.authenticate(ctx, token); err == nil {
			t.Errorf("%s: accepted as %+v", name, u)
		}
	}

	// A token from another issuer, or no JWT at all, goes to TokenReview.
	for _, token := range []string{p.token(t, map[string]any{"iss": "https://elsewhere.example"}), "a-kubernetes-token"} {
		u, err := s.authenticate(ctx, token)
		if err != nil || u.Name != "via-tokenreview" {
			t.Errorf("token %q…: %+v, %v; want the TokenReview path", token[:10], u, err)
		}
	}
}

func TestHandleAuthConfig(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Server{}).handleAuthConfig(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/config", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("without OIDC: %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	(&Server{OIDC: &OIDCConfig{IssuerURL: testIssuer, ClientID: "agentidp-console"}}).handleAuthConfig(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/config", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), testIssuer) {
		t.Errorf("with OIDC: %d %s", rec.Code, rec.Body.String())
	}
}

var _ = Describe("API server with OIDC sign-in", func() {
	It("impersonates the verified OIDC identity, so RBAC bound to it decides what it sees", func() {
		p := newTestProvider(GinkgoT())
		DeferCleanup(p.keys.Close)
		httpClient, err := rest.HTTPClientFor(cfg)
		Expect(err).NotTo(HaveOccurred())
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer((&Server{Config: cfg, Scheme: scheme.Scheme, Mapper: mapper, OIDC: p.config()}).Handler())
		DeferCleanup(srv.Close)

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("oidc")}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		Expect(k8sClient.Create(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "seen", Namespace: ns.Name},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
			},
		})).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "oidc-viewer", Namespace: ns.Name},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"managedagents"}, Verbs: []string{"get", "list"}}}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		// Bound to the group, prefixed: the token's "platform" group becomes oidc:platform.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "oidc-viewer", Namespace: ns.Name},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "oidc:platform"}}})).To(Succeed())

		get := func(token, path string) (int, map[string]any) {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			var body map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&body)
			return resp.StatusCode, body
		}
		status, body := get(p.token(GinkgoT(), nil), "/api/v1/me")
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["username"]).To(Equal("oidc:alice@example.com"))
		status, body = get(p.token(GinkgoT(), nil), "/api/v1/agents?namespace="+ns.Name)
		Expect(status).To(Equal(http.StatusOK), "%v", body)
		Expect(body["agents"].([]any)).To(HaveLen(1))

		By("the same person without the group sees a 403 from their own RBAC")
		status, _ = get(p.token(GinkgoT(), map[string]any{"groups": []string{}}), "/api/v1/agents?namespace="+ns.Name)
		Expect(status).To(Equal(http.StatusForbidden))

		By("a token for another client is refused outright")
		status, _ = get(p.token(GinkgoT(), map[string]any{"aud": "someone-else"}), "/api/v1/me")
		Expect(status).To(Equal(http.StatusUnauthorized))

		By("the console learns where to sign in")
		resp, err := http.Get(srv.URL + "/api/v1/auth/config")
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		_ = resp.Body.Close()
	})
})
