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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// WorkspaceEnvVar names the harness's persistent workspace directory (sandbox.workspace's
// mountPath). The coding harnesses read it; it is set only when a workspace is mounted.
const WorkspaceEnvVar = "AGENTIDP_WORKSPACE"

// IntuticGateURLEnvVar names Intutic's tool-call gate the harness asks before each call to a
// platform tool (GuardrailPolicy intutic.toolGates): set only when the policy runs them. A
// platform name, so an agent's own env cannot unset it.
const IntuticGateURLEnvVar = "AGENTIDP_INTUTIC_GATE_URL"

// UserEnv renders a harness's own env (its class's defaults and the agent's spec.harness.env,
// merged by Resolve) in the unstructured shape BuildEnv's output uses, so a builder can append
// it to the platform's env. Admission has already refused reserved names in both.
func UserEnv(vars []corev1.EnvVar) ([]any, error) {
	env := make([]any, 0, len(vars))
	for i := range vars {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&vars[i])
		if err != nil {
			return nil, fmt.Errorf("rendering harness env %s: %w", vars[i].Name, err)
		}
		env = append(env, u)
	}
	return env, nil
}
