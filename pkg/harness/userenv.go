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

package harness

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// WorkspaceEnvVar names the harness's persistent workspace directory (sandbox.workspace's
// mountPath). The coding harnesses read it; it is set only when a workspace is mounted.
const WorkspaceEnvVar = "AGENTIDP_WORKSPACE"

// reservedEnvPrefixes and reservedEnvNames are the environment the platform sets on a harness
// container itself (BuildEnv, ProxyEnv, WorkspaceEnvVar). A user's spec.harness.env may not
// name them: a second definition would either shadow the platform's (pointing the harness at
// another model or tool) or be shadowed by it, and neither is what its author meant.
var (
	reservedEnvPrefixes = []string{"AGENTIDP_", "TOOL_"}
	reservedEnvNames    = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}
)

// ReservedEnv reports whether name is an environment variable the platform owns on a harness
// container. The proxy variables are matched in either case, since HTTP clients read both.
func ReservedEnv(name string) bool {
	for _, p := range reservedEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, n := range reservedEnvNames {
		if strings.EqualFold(name, n) {
			return true
		}
	}
	return false
}

// UserEnv renders spec.harness.env in the unstructured shape BuildEnv's output uses, so a
// builder can append it to the platform's env. Admission has already refused reserved names.
func UserEnv(spec platformv1beta1.HarnessSpec) ([]any, error) {
	env := make([]any, 0, len(spec.Env))
	for i := range spec.Env {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&spec.Env[i])
		if err != nil {
			return nil, fmt.Errorf("rendering harness.env[%s]: %w", spec.Env[i].Name, err)
		}
		env = append(env, u)
	}
	return env, nil
}
