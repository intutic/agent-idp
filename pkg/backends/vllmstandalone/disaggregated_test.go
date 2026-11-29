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

package vllmstandalone

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

func engineOf(spec corev1.PodSpec) corev1.Container {
	return spec.Containers[slices.IndexFunc(spec.Containers, func(c corev1.Container) bool { return c.Name == ContainerName })]
}

func argAfter(c corev1.Container, flag string) string {
	if i := slices.Index(c.Args, flag); i >= 0 && i+1 < len(c.Args) {
		return c.Args[i+1]
	}
	return ""
}

func TestBuildDisaggregated(t *testing.T) {
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
	pool.Spec.Serving.Disaggregation = &platformv1beta1.ModelPoolDisaggregation{PrefillReplicas: 2, DecodeReplicas: 3}
	load := modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{})
	prefill, decode := BuildDisaggregated(pool, "vllm/vllm-openai:v0.31.0", "ghcr.io/llm-d/llm-d-router-disagg-sidecar:v1.0.0", load, false)
	plainInit := len(BuildDeployment(pool, "img", load, false).Spec.Template.Spec.InitContainers)

	// Prefill: its own Deployment and selector, vLLM on the serving port, role prefill.
	if prefill.Name != "qwen-pool-prefill" || *prefill.Spec.Replicas != 2 {
		t.Errorf("prefill = %s x%d, want qwen-pool-prefill x2", prefill.Name, *prefill.Spec.Replicas)
	}
	if prefill.Spec.Selector.MatchLabels[appLabelKey] != "qwen-pool-prefill" ||
		prefill.Spec.Template.Labels[appLabelKey] != "qwen-pool-prefill" || prefill.Spec.Template.Labels[LabelRole] != "prefill" ||
		prefill.Spec.Template.Labels[platformv1beta1.LabelModelPool] != "qwen-pool" {
		t.Errorf("prefill labels = %v, selector %v", prefill.Spec.Template.Labels, prefill.Spec.Selector.MatchLabels)
	}
	p := engineOf(prefill.Spec.Template.Spec)
	if argAfter(p, "--port") != "8000" || argAfter(p, "--kv-transfer-config") != kvTransferConfig || len(prefill.Spec.Template.Spec.InitContainers) != plainInit {
		t.Errorf("prefill engine args = %v, init containers %d (want no sidecar)", p.Args, len(prefill.Spec.Template.Spec.InitContainers))
	}
	if got := p.Resources.Limits["nvidia.com/gpu"]; got.Value() != 1 {
		t.Errorf("prefill GPU limit = %v, want 1", got)
	}

	checkDecode(t, pool, decode, plainInit)

	// The pool's plain Deployment is untouched by the builder.
	if plain := BuildDeployment(pool, "img", load, false); plain.Spec.Template.Labels[LabelRole] != "" ||
		len(plain.Spec.Template.Spec.InitContainers) != plainInit {
		t.Error("BuildDeployment must not share state with BuildDisaggregated's copies")
	}
}

// checkDecode checks the decode Deployment: the pool's usual one and selector, vLLM behind the
// routing sidecar.
func checkDecode(t *testing.T, pool *platformv1beta1.ModelPool, decode *appsv1.Deployment, plainInit int) {
	t.Helper()
	d := engineOf(decode.Spec.Template.Spec)
	if decode.Name != DeploymentName(pool) || *decode.Spec.Replicas != 3 || decode.Spec.Selector.MatchLabels[appLabelKey] != DeploymentName(pool) {
		t.Errorf("decode = %s x%d selector %v", decode.Name, *decode.Spec.Replicas, decode.Spec.Selector.MatchLabels)
	}
	if decode.Spec.Template.Labels[LabelRole] != "decode" || decode.Spec.Template.Labels[platformv1beta1.LabelModelPool] != "qwen-pool" {
		t.Errorf("decode labels = %v", decode.Spec.Template.Labels)
	}
	if argAfter(d, "--port") != "8200" || d.ReadinessProbe.HTTPGet.Port.IntValue() != 8200 || argAfter(d, "--kv-transfer-config") != kvTransferConfig {
		t.Errorf("decode engine args = %v, readiness port %v", d.Args, d.ReadinessProbe.HTTPGet.Port)
	}
	if !slices.ContainsFunc(d.Env, func(e corev1.EnvVar) bool { return e.Name == "VLLM_NIXL_SIDE_CHANNEL_HOST" }) {
		t.Error("the decode engine must advertise its pod IP for NIXL")
	}
	init := decode.Spec.Template.Spec.InitContainers
	if len(init) != plainInit+1 {
		t.Fatalf("decode init containers = %d, want the plain pool's %d plus the sidecar", len(init), plainInit)
	}
	sidecar := init[len(init)-1]
	if sidecar.Name != SidecarContainerName || sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
		!slices.Contains(sidecar.Args, "--port=8000") || !slices.Contains(sidecar.Args, "--model-server-port=8200") ||
		!slices.Contains(sidecar.Args, "--kv-connector=nixlv2") {
		t.Errorf("sidecar = %+v", sidecar)
	}

}
