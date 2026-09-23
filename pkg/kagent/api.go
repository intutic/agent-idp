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

package kagent

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// API selects which kagent API this adapter renders against. Two are known:
//
//   - v1alpha2 (kagent 0.10.x, the default): one Agent per ManagedAgent, a Deployment and a
//     per-agent Service behind it, HTTP JSON-RPC A2A on that Service. Everything this operator
//     shipped through M25 runs on it.
//   - v1alpha3 (kagent 1.0.0-alpha2, opt-in, KAGENT_API_VERSION=v1alpha3): Agent is gone;
//     an AgentTemplate (behaviour) is admitted by a Harness (runtime) and runs as a Substrate
//     actor in a gVisor worker pool. No per-agent Deployment or Service exists; invocation is
//     gRPC A2A on the kagent controller against an AgentInstance. See
//     docs/roadmap/kagent-v1-mapping.md for what that changes and why the default stays here.
//
// The zero value is the default, so an unset field behaves exactly as the code did before
// the switch existed.
type API struct {
	Version string
}

// The two supported APIs.
var (
	V1alpha2 = API{Version: "v1alpha2"}
	V1alpha3 = API{Version: "v1alpha3"}
	Default  = V1alpha2
)

// ParseAPIVersion maps the KAGENT_API_VERSION setting to an API: "" is the default, anything
// but the two known versions is an error — a typo must fail the operator at startup rather
// than render objects against an API that does not exist.
func ParseAPIVersion(s string) (API, error) {
	switch s {
	case "":
		return Default, nil
	case V1alpha2.Version:
		return V1alpha2, nil
	case V1alpha3.Version:
		return V1alpha3, nil
	default:
		return API{}, fmt.Errorf("unsupported kagent API version %q (want %s or %s)", s, V1alpha2.Version, V1alpha3.Version)
	}
}

func (a API) version() string {
	if a.Version == "" {
		return Default.Version
	}
	return a.Version
}

// IsV1alpha3 reports whether the AgentTemplate + Harness API is selected.
func (a API) IsV1alpha3() bool { return a.version() == V1alpha3.Version }

// GVK returns kind at this API's version.
func (a API) GVK(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: Group, Version: a.version(), Kind: kind}
}

// The kinds both APIs serve.
func (a API) ModelConfigGVK() schema.GroupVersionKind     { return a.GVK("ModelConfig") }
func (a API) RemoteMCPServerGVK() schema.GroupVersionKind { return a.GVK("RemoteMCPServer") }

// AgentGVK is v1alpha2's Agent. Calling it on v1alpha3 still yields a well-formed GVK for a
// kind that API does not serve — callers gate on IsV1alpha3 first.
func (a API) AgentGVK() schema.GroupVersionKind { return a.GVK("Agent") }

// The kinds only v1alpha3 serves.
func (a API) AgentTemplateGVK() schema.GroupVersionKind { return a.GVK("AgentTemplate") }
func (a API) HarnessGVK() schema.GroupVersionKind       { return a.GVK("Harness") }

// ControllerGRPCEndpoint is where kagent v1 is spoken to: the controller's single gRPC port
// (AgentInstanceService and A2A v1.0 both live there). The scheme is grpc:// so nothing
// mistakes it for the v1alpha2 HTTP URL AgentEndpoint returns.
func ControllerGRPCEndpoint(kagentNamespace string) string {
	if kagentNamespace == "" {
		kagentNamespace = DefaultNamespace
	}
	return fmt.Sprintf("grpc://%s.%s.svc.cluster.local:%d", ControllerServiceName, kagentNamespace, ControllerPort)
}
