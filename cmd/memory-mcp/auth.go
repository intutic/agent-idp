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
	"crypto/subtle"
	"log"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/memory"
)

// requireBindingToken admits a call for /mcp/{namespace}/{binding} only with that binding's own
// bearer (the Secret memory.MCPTokenSecretName names, which the operator generates). The path
// alone used to be the whole authorization, and every caller this server's NetworkPolicy
// admits — kagent, the guardians, Substrate's egress gateway — is shared across tenants, so
// knowing another binding's path was enough to read its memory. The SPIFFE listener (mtls.go)
// is not wrapped: its caller is the platform gateway, authorized by its SVID.
func requireBindingToken(c client.Reader, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace, binding := r.PathValue("namespace"), r.PathValue("binding")
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || got == "" {
			unauthorized(w, "missing bearer token")
			return
		}
		secret := &corev1.Secret{}
		if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: memory.MCPTokenSecretName(binding)}, secret); err != nil {
			log.Printf("memory-mcp: reading the token for %s/%s: %v", namespace, binding, err)
			unauthorized(w, "no token is issued for this binding")
			return
		}
		want := secret.Data[kagent.RemoteMCPServerCredentialKey]
		if len(want) == 0 || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			unauthorized(w, "bearer token does not match this binding")
			return
		}
		next(w, r)
	}
}

func unauthorized(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", `Bearer realm="memory-mcp"`)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"memory-mcp: ` + message + `"}}`))
}
