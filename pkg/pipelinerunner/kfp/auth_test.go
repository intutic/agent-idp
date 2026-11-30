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

package kfp

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A Data Science Pipelines server sits behind kube-rbac-proxy: TLS from OpenShift's service CA and
// a bearer token, re-read on each call as a projected token rotates.
func TestRunnerSendsTokenAndTrustsCAFile(t *testing.T) {
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		if got != "Bearer second" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "service-ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Endpoint: srv.URL, TokenFile: token, CAFile: ca}
	if err := r.Healthy(context.Background()); err == nil || got != "Bearer first" {
		t.Fatalf("first call: err %v, Authorization %q", err, got)
	}
	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Healthy(context.Background()); err != nil {
		t.Fatalf("after the token rotated: %v", err)
	}
	if err := (&Runner{Endpoint: srv.URL}).Healthy(context.Background()); err == nil {
		t.Fatal("without the CA file the server's certificate must not be trusted")
	}
}
