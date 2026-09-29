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

package gatewayextproc

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"
)

// JWKSRelayPath is where JWKSRelay serves the cluster's service-account signing keys, on the
// session router's listener.
const JWKSRelayPath = "/jwks/kubernetes"

// JWKSRelay serves the Kubernetes API server's service-account signing keys (/openid/v1/jwks)
// to agentgateway's controller, which validates workloads' projected tokens with them (P7).
// The API server serves them to authenticated clients only, over its own CA; this process
// holds both, so the gateway fetches a plain in-cluster URL instead — the same on kind and on
// a managed cluster whose issuer is not reachable anonymously. The keys are cached for TTL and
// the last good copy is served while the API server does not answer.
type JWKSRelay struct {
	// Fetch reads the JWKS document from the API server.
	Fetch func(ctx context.Context) ([]byte, error)
	// TTL is how long a fetched document is served before it is fetched again.
	TTL time.Duration

	mu      sync.Mutex
	body    []byte
	fetched time.Time
}

func (j *JWKSRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := j.keys(r.Context())
	if err != nil {
		log.Printf("gatewayextproc: fetching the cluster's service-account keys: %v", err)
		http.Error(w, "the cluster's service-account keys are not available", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/jwk-set+json")
	_, _ = w.Write(body)
}

func (j *JWKSRelay) keys(ctx context.Context) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.body != nil && time.Since(j.fetched) < j.TTL {
		return j.body, nil
	}
	body, err := j.Fetch(ctx)
	if err != nil {
		if j.body != nil {
			return j.body, nil // the last good keys, until the API server answers again
		}
		return nil, err
	}
	j.body, j.fetched = body, time.Now()
	return body, nil
}
