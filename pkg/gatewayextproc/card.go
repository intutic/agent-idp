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
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
)

// M22: the gateway serves each agent's A2A discovery document from its AgentCard, so the
// document a client discovers IS the platform's projected twin (owner, policies, cost, risk)
// rather than whatever static card the harness image ships. Answered at the request_headers
// phase with an immediate response — the agent's own pod is never asked.
//
// Fail-open like the rest of this hook: no CardSource, no card yet, or a lookup error all
// let the request continue to the agent's own card.

// CardSource renders the A2A card JSON for namespace/name. ok is false when there is no
// projected card to serve.
type CardSource interface {
	Card(ctx context.Context, namespace, name string) (doc []byte, ok bool, err error)
}

// cardPathSuffixes are the well-known card locations under an agent's gateway path: the
// current A2A name and the pre-0.3 one clients still request.
var cardPathSuffixes = []string{"/.well-known/agent-card.json", "/.well-known/agent.json"}

// isCardRequest reports whether method/path is a card fetch for an agent path. path may
// carry a query string.
func isCardRequest(method, path string) bool {
	if method != "GET" {
		return false
	}
	path, _, _ = strings.Cut(path, "?")
	for _, suffix := range cardPathSuffixes {
		if strings.HasSuffix(path, suffix) {
			namespace, name, ok := parseAgentPath(path)
			// The suffix must sit directly under /a2a/<namespace>/<name>.
			return ok && path == agentPathPrefix+namespace+"/"+name+suffix
		}
	}
	return false
}

// cardResponse answers the request_headers phase with doc as a 200 application/json body.
func cardResponse(doc []byte) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status: &typev3.HttpStatus{Code: typev3.StatusCode_OK},
				Headers: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
					{Header: &corev3.HeaderValue{Key: "content-type", Value: "application/json"}},
					{Header: &corev3.HeaderValue{Key: "x-agentidp-card-source", Value: "agentcard"}},
				}},
				Body:    doc,
				Details: "agentidp-gatewayextproc-agentcard",
			},
		},
	}
}
