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

// API is the kagent API this adapter renders against: kagent 1.0's v1alpha3 (group
// api.kagent.dev). An Agent names its AgentTemplate (behaviour) and Harness (runtime) and runs as
// Substrate actors in a gVisor worker pool, one per conversation (a Session). No per-agent
// Deployment or Service exists. See docs/roadmap/kagent-v1-mapping.md.
//
// kagent 0.10.x (v1alpha2) was supported until 2026-10-23 and is no longer.
type API struct {
	Version string
}

// V1alpha3 is the only supported API, and the default.
var (
	V1alpha3 = API{Version: "v1alpha3"}
	Default  = V1alpha3
)

// ParseAPIVersion maps the KAGENT_API_VERSION setting to an API: "" and v1alpha3 are kagent 1.0;
// anything else, kagent 0.10's v1alpha2 included, is an error, so the operator fails at startup
// rather than render objects against an API it no longer speaks.
func ParseAPIVersion(s string) (API, error) {
	switch s {
	case "", V1alpha3.Version:
		return V1alpha3, nil
	case "v1alpha2":
		return API{}, fmt.Errorf("kagent 0.10.x (KAGENT_API_VERSION=v1alpha2) is no longer supported: install kagent 1.0 and leave KAGENT_API_VERSION unset")
	default:
		return API{}, fmt.Errorf("unsupported kagent API version %q (want %s)", s, V1alpha3.Version)
	}
}

func (a API) version() string {
	if a.Version == "" {
		return Default.Version
	}
	return a.Version
}

// GVK returns kind at this API's group and version.
func (a API) GVK(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: GroupV1, Version: a.version(), Kind: kind}
}

// The kinds this adapter renders.
func (a API) ModelConfigGVK() schema.GroupVersionKind     { return a.GVK("ModelConfig") }
func (a API) RemoteMCPServerGVK() schema.GroupVersionKind { return a.GVK("RemoteMCPServer") }

// AgentGVK is kagent 1.0's Agent: it names an AgentTemplate and a Harness.
func (a API) AgentGVK() schema.GroupVersionKind         { return a.GVK("Agent") }
func (a API) AgentTemplateGVK() schema.GroupVersionKind { return a.GVK("AgentTemplate") }
func (a API) HarnessGVK() schema.GroupVersionKind       { return a.GVK("Harness") }

// ControllerGRPCEndpoint is where kagent v1 is spoken to: the controller's single gRPC port
// (SessionService and A2A v1.0 both live there).
func ControllerGRPCEndpoint(kagentNamespace string) string {
	if kagentNamespace == "" {
		kagentNamespace = DefaultNamespace
	}
	return fmt.Sprintf("grpc://%s.%s.svc.cluster.local:%d", ControllerServiceName, kagentNamespace, ControllerPort)
}
