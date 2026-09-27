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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestReservedEnv(t *testing.T) {
	for name, want := range map[string]bool{
		"AGENTIDP_MODEL_NAME": true, "AGENTIDP_WORKSPACE": true, "TOOL_SEARCH_URL": true,
		"HTTP_PROXY": true, "https_proxy": true, "No_Proxy": true,
		"LOG_LEVEL": false, "MY_AGENTIDP_X": false, "TOOLS": false, "HTTP_PROXY_EXTRA": false,
	} {
		if got := ReservedEnv(name); got != want {
			t.Errorf("ReservedEnv(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestUserEnv(t *testing.T) {
	spec := platformv1beta1.HarnessSpec{Env: []corev1.EnvVar{
		{Name: "LOG_LEVEL", Value: "debug"},
		{Name: "API_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "token"}}},
	}}
	env, err := UserEnv(spec)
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
	if env, _ := UserEnv(platformv1beta1.HarnessSpec{}); len(env) != 0 {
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
