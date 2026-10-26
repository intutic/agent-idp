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
	"testing"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// A sandboxed agent's backend is the port its sandbox endpoint names: a bridged class's a2aPort
// (an AgentCore Runtime image keeps 8080 for /invocations), or the contract's port.
func TestBackendTargetUsesTheSandboxEndpointsPort(t *testing.T) {
	r := &GatewayReconciler{}
	enabled := true
	for _, c := range []struct {
		endpoint string
		want     int32
	}{
		{"http://a-sandbox.ns.svc.cluster.local:8081/v1/tasks", 8081},
		{"http://a-sandbox.ns.svc.cluster.local:8080/v1/tasks", harness.Port},
		{"http://a-sandbox.ns.svc.cluster.local/v1/tasks", harness.Port},
	} {
		ma := &platformv1beta1.ManagedAgent{}
		ma.Spec.Harness.Type = "AgentCore"
		ma.Spec.Sandbox.Enabled = &enabled
		ma.Status.Endpoint = c.endpoint
		host, port, err := r.backendTarget(ma, false)
		if err != nil {
			t.Fatalf("%s: %v", c.endpoint, err)
		}
		if host != "a-sandbox.ns.svc.cluster.local" || port != c.want {
			t.Errorf("%s: backend = %s:%d, want port %d", c.endpoint, host, port, c.want)
		}
	}
}
