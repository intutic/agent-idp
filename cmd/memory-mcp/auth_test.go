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
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/memory"
)

func TestRequireBindingToken(t *testing.T) {
	token := func(ns, binding, value string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: memory.MCPTokenSecretName(binding)},
			Data: kagent.BearerHeaderSecretData([]byte(value))}
	}
	c := fake.NewClientBuilder().WithObjects(token("team-a", "notes", "a-token"), token("team-b", "notes", "b-token")).Build()
	reached := false
	h := requireBindingToken(c, func(w http.ResponseWriter, _ *http.Request) { reached = true })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp/{namespace}/{binding}", h)

	for _, tc := range []struct {
		name, path, auth string
		want             int
	}{
		{"its own token", "/mcp/team-a/notes", "Bearer a-token", http.StatusOK},
		{"another binding's token", "/mcp/team-a/notes", "Bearer b-token", http.StatusUnauthorized},
		{"no token", "/mcp/team-a/notes", "", http.StatusUnauthorized},
		{"the token without Bearer", "/mcp/team-a/notes", "a-token", http.StatusUnauthorized},
		{"a binding with no token issued", "/mcp/team-a/other", "Bearer a-token", http.StatusUnauthorized},
	} {
		reached = false
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if tc.want == http.StatusOK && !reached {
			t.Errorf("%s: refused with %d", tc.name, rec.Code)
		}
		if tc.want != http.StatusOK && (reached || rec.Code != tc.want) {
			t.Errorf("%s: status %d, reached %v; want %d and refused", tc.name, rec.Code, reached, tc.want)
		}
	}
}
