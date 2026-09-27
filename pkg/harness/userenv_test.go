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
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// reservedByCRD mirrors the CEL rule on HarnessSpec.env and HarnessClassDefaults.env, which is
// what refuses these names (api/v1beta1).
func reservedByCRD(name string) bool {
	return strings.HasPrefix(name, "AGENTIDP_") || strings.HasPrefix(name, "TOOL_") ||
		slices.Contains([]string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}, strings.ToUpper(name))
}

// TestPlatformEnvIsReserved guards the CEL rule against the builders: every variable the
// platform sets on a harness must be one an author's env is refused, or an author could shadow
// it (a new platform variable outside AGENTIDP_* needs the rule extended, in both CRDs).
func TestPlatformEnvIsReserved(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{SystemMessage: "s"}}}
	env := BuildEnv(ma, "http://m/v1", "m", []ResolvedTool{{Name: "search", URL: "http://s", CredentialSecretName: "c", Protocol: "utcp"}}, "http://a")
	env = append(env, ProxyEnv("http://proxy:3128")...)
	env = append(env, map[string]any{"name": WorkspaceEnvVar})
	for _, e := range env {
		name := e.(map[string]any)["name"].(string)
		if !reservedByCRD(name) {
			t.Errorf("the platform sets %s, which the CRD's env rule does not reserve", name)
		}
	}
	for _, name := range []string{"LOG_LEVEL", "MY_AGENTIDP_X", "TOOLS", "HTTP_PROXY_EXTRA"} {
		if reservedByCRD(name) {
			t.Errorf("%s is reserved but is not the platform's", name)
		}
	}
}

func TestUserEnv(t *testing.T) {
	env, err := UserEnv([]corev1.EnvVar{
		{Name: "LOG_LEVEL", Value: "debug"},
		{Name: "API_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "token"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
	if e := env[0].(map[string]any); e["name"] != "LOG_LEVEL" || e["value"] != "debug" {
		t.Errorf("env[0] = %v", e)
	}
	ref := env[1].(map[string]any)["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
	if ref["name"] != "creds" || ref["key"] != "token" {
		t.Errorf("env[1].valueFrom.secretKeyRef = %v", ref)
	}
	if env, _ := UserEnv(nil); len(env) != 0 {
		t.Errorf("no env gives %v", env)
	}
}

func TestRuntimeOf(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{}
	if got := RuntimeOf(ma); got != RuntimeKagent {
		t.Errorf("unset sandbox.enabled: %s", got)
	}
	ma.Spec.Sandbox.Enabled = ptr.To(false)
	if got := RuntimeOf(ma); got != RuntimeKagent {
		t.Errorf("sandbox.enabled=false: %s", got)
	}
	ma.Spec.Sandbox.Enabled = ptr.To(true)
	if got := RuntimeOf(ma); got != RuntimeSandbox {
		t.Errorf("sandbox.enabled=true: %s", got)
	}
}
