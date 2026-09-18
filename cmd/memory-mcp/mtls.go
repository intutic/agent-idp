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
	"fmt"
	"strings"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
)

// M21: memory-mcp's optional SPIFFE mTLS listener — the upstream half of a
// credentialSource=spiffe ToolBinding's gateway backend leg (see
// internal/controller/toolbinding_controller.go's reconcileSpiffeCredential). When
// SPIFFE_ENDPOINT_SOCKET is set (the standard go-spiffe env var, pointing at the
// csi.spiffe.io-mounted Workload API socket), main serves the same mux over mTLS on
// MTLS_ADDR using this pod's own rotating X.509-SVID, accepting ONLY the SPIFFE IDs listed in
// MTLS_AUTHORIZED_IDS (in practice: the shared agentgateway's own identity). The plaintext
// :8080 listener is unchanged, so secret-path/direct consumers are unaffected.
//
// Granularity, documented honestly: agentgateway presents ONE SVID per gateway Deployment
// (its AgentgatewayParameters.spec.spiffe identity), not one per calling agent or per
// ToolBinding — this listener authenticates "the call came through the platform gateway",
// not "the call came from agent X". Per-agent authorization stays where it already lives
// (the gateway's own route/ext_proc layer and the binding-scoped URL path).

const (
	envSpiffeSocket     = "SPIFFE_ENDPOINT_SOCKET"
	envMTLSAddr         = "MTLS_ADDR"
	envMTLSAuthorizedID = "MTLS_AUTHORIZED_IDS"
	defaultMTLSAddr     = ":8443"
)

// parseAuthorizedIDs turns a comma-separated SPIFFE ID list into a tlsconfig.Authorizer.
// An empty list is an error, never tlsconfig.AuthorizeAny(): a SPIFFE listener that accepts
// every workload in the trust domain would be a silent downgrade of the whole point of it.
func parseAuthorizedIDs(raw string) (tlsconfig.Authorizer, error) {
	var ids []spiffeid.ID
	for s := range strings.SplitSeq(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		id, err := spiffeid.FromString(s)
		if err != nil {
			return nil, fmt.Errorf("parsing %s entry %q: %w", envMTLSAuthorizedID, s, err)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%s must list at least one SPIFFE ID when %s is set", envMTLSAuthorizedID, envSpiffeSocket)
	}
	return tlsconfig.AuthorizeOneOf(ids...), nil
}
