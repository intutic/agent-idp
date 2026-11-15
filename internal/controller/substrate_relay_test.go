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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

func TestSubstrateRelay(t *testing.T) {
	var reviews int
	users := map[string]string{
		"team-a-token": "system:serviceaccount:team-a:tf-sandbox-server",
		"other-token":  "system:serviceaccount:team-a:default",
	}
	services := []client.Object{
		&platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: "tf", Namespace: "team-a"},
			Spec: platformv1beta1.SandboxServiceSpec{ClassName: "substrate-gvisor"}},
		&platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "substrate-gvisor"},
			Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderSubstrate}},
	}
	scheme := runtime.NewScheme()
	_ = platformv1beta1.AddToScheme(scheme)
	reviewer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(services...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			tr := obj.(*authenticationv1.TokenReview)
			reviews++
			if u, ok := users[tr.Spec.Token]; ok && len(tr.Spec.Audiences) == 1 && tr.Spec.Audiences[0] == substrate.RelayAudience {
				tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: tr.Spec.Audiences,
					User: authenticationv1.UserInfo{Username: u}}
			}
			return nil
		},
	}).Build()
	api := newFakeAteAPI()
	for name, template := range map[string]string{"sbx-1": "sbxt-tf-0123456789", "agent": "kagent-template"} {
		api.actors[name] = &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "team-a", Name: name},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: "team-a", Name: template}}
	}
	router := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{r.URL.Path, r.Header.Get(substrate.TargetActorHeader),
			r.Header.Get(substrate.RelayTokenHeader), r.Header.Get("Authorization")}, "|"))
	}))
	defer router.Close()
	u, _ := url.Parse(router.URL)
	relay := httptest.NewServer((&SubstrateRelay{Client: reviewer, API: api, Router: u,
		TLS: router.Client().Transport.(*http.Transport).TLSClientConfig}).Handler())
	defer relay.Close()

	callAt := func(t *testing.T, base, method, path, token, actor string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader("{}"))
		if token != "" {
			req.Header.Set(substrate.RelayTokenHeader, token)
		}
		if actor != "" {
			req.Header.Set(substrate.TargetActorHeader, actor)
		}
		req.Header.Set("Authorization", "Bearer daemon-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	call := func(token, actor string) (int, string) {
		t.Helper()
		return callAt(t, relay.URL, http.MethodPost, "/exec", token, actor)
	}
	if code, body := call("team-a-token", "team-a/sbx-1"); code != http.StatusOK || body != "/exec|team-a/sbx-1||Bearer daemon-token" {
		t.Fatalf("own actor: %d %q (the relay token must not reach the router; the daemon's bearer must)", code, body)
	}
	if code, _ := call("team-a-token", "team-b/sbx-1"); code != http.StatusForbidden {
		t.Errorf("another namespace's actor: %d", code)
	}
	if code, _ := call("team-a-token", "team-a/agent"); code != http.StatusForbidden {
		t.Errorf("kagent's actor in the same atespace: %d", code)
	}
	if code, _ := call("team-a-token", "team-a/sbx-1, team-b/x"); code != http.StatusForbidden {
		t.Errorf("a listed target: %d", code)
	}
	if code, _ := call("other-token", "team-a/sbx-1"); code != http.StatusForbidden {
		t.Errorf("another service account in the namespace: %d", code)
	}
	if code, _ := callAt(t, relay.URL, http.MethodGet, "/exec", "team-a-token", "team-a/sbx-1"); code != http.StatusForbidden {
		t.Errorf("a GET of /exec: %d", code)
	}
	if code, body := callAt(t, relay.URL, http.MethodGet, "/files", "team-a-token", "team-a/sbx-1"); code != http.StatusOK || body != "/files|team-a/sbx-1||Bearer daemon-token" {
		t.Errorf("a download (GET /files): %d %q", code, body)
	}
	if code, _ := callAt(t, relay.URL, http.MethodDelete, "/files", "team-a-token", "team-a/sbx-1"); code != http.StatusForbidden {
		t.Errorf("a DELETE of /files: %d", code)
	}
	if code, _ := callAt(t, relay.URL, http.MethodPost, "/admin", "team-a-token", "team-a/sbx-1"); code != http.StatusForbidden {
		t.Errorf("another path: %d", code)
	}
	if code, _ := call("", "team-a/sbx-1"); code != http.StatusUnauthorized {
		t.Errorf("no token: %d", code)
	}
	if code, _ := call("forged", "team-a/sbx-1"); code != http.StatusUnauthorized {
		t.Errorf("an unauthenticated token: %d", code)
	}
	if code, _ := call("team-a-token", ""); code != http.StatusBadRequest {
		t.Errorf("no actor: %d", code)
	}
	if reviews != 3 {
		t.Errorf("TokenReviews = %d, want 3 (one per distinct token, a refused one too, each remembered)", reviews)
	}
	busy := 0
	for i := range 2 * relayReviewBurst {
		if code, _ := call(fmt.Sprintf("junk-%d", i), "team-a/sbx-1"); code == http.StatusTooManyRequests {
			busy++
		}
	}
	if busy == 0 || reviews > 3+relayReviewBurst+relayReviewRate {
		t.Errorf("a flood of distinct junk tokens: %d refused as busy, %d TokenReviews; want the reviews bounded", busy, reviews)
	}
	if code, _ := call("team-a-token", "team-a/sbx-1"); code != http.StatusOK {
		t.Errorf("a remembered token during a flood: %d, want it served without a review", code)
	}
}
