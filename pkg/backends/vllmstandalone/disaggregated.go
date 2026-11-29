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
	"fmt"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

// Prefill/decode disaggregation (serving.disaggregation), in llm-d's shape (llm-d-router v1.0.0,
// deploy/components/vllm-{prefill,decode} and docs/disaggregation.md):
//   - prefill replicas run vLLM on ServingPort and compute a prompt's KV cache;
//   - decode replicas run vLLM on DecodeEnginePort behind llm-d's routing sidecar on ServingPort,
//     which, for a request the endpoint picker paired with a prefill replica, has that replica
//     prefill first and pulls the KV cache over NIXL before decoding;
//   - every replica carries llm-d.ai/role (prefill or decode), which the picker's P/D profile
//     filters on, and the pool label, which the InferencePool selects.
//
// The decode Deployment keeps the pool's usual name, selector and Service, so a pool switches in
// and out of disaggregation in place; the prefill Deployment is the extra one.

// LabelRole is llm-d's prefill/decode role label.
const LabelRole = "llm-d.ai/role"

// DecodeEnginePort is where vLLM listens on a decode replica, behind the sidecar: llm-d's sidecar
// proxies to it by default.
const DecodeEnginePort = 8200

// SidecarContainerName is the routing sidecar's container (a native sidecar: an init container
// that keeps running).
const SidecarContainerName = "routing-sidecar"

// kvTransferConfig has vLLM hand KV caches over NIXL, in both directions; the sidecar's
// --kv-connector nixlv2 is its name for the same protocol.
const kvTransferConfig = `{"kv_connector":"NixlConnector","kv_role":"kv_both"}`

// PrefillDeploymentName is a disaggregated pool's prefill Deployment.
func PrefillDeploymentName(pool *platformv1beta1.ModelPool) string { return pool.Name + "-prefill" }

// Disaggregated reports whether pool runs prefill and decode replicas apart.
func Disaggregated(pool *platformv1beta1.ModelPool) bool {
	return pool.Spec.Serving.Disaggregation != nil
}

// BuildDisaggregated renders a disaggregated pool's two Deployments from BuildDeployment's: the
// prefill one, and the decode one (the pool's usual Deployment) with the routing sidecar in front
// of vLLM. sidecarImage is llm-d's routing sidecar; memoryIsolated is BuildDeployment's.
func BuildDisaggregated(pool *platformv1beta1.ModelPool, image, sidecarImage string, load modelsync.Load,
	memoryIsolated bool) (prefill, decode *appsv1.Deployment) {
	d := pool.Spec.Serving.Disaggregation

	prefill = BuildDeployment(pool, image, load, memoryIsolated)
	prefill.Name = PrefillDeploymentName(pool)
	prefillSelector := map[string]string{appLabelKey: prefill.Name}
	prefill.Spec.Selector.MatchLabels = prefillSelector
	prefill.Spec.Replicas = ptr.To(max(d.PrefillReplicas, 1))
	prefill.Spec.Template.Labels = withRole(podLabels(pool), prefillSelector, "prefill")
	engine(&prefill.Spec.Template.Spec, ServingPort)

	decode = BuildDeployment(pool, image, load, memoryIsolated)
	decode.Spec.Replicas = ptr.To(max(d.DecodeReplicas, 1))
	decode.Spec.Template.Labels = withRole(podLabels(pool), nil, "decode")
	podSpec := &decode.Spec.Template.Spec
	engine(podSpec, DecodeEnginePort)
	podSpec.InitContainers = append(podSpec.InitContainers, corev1.Container{
		Name:          SidecarContainerName,
		Image:         sidecarImage,
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Args: []string{
			fmt.Sprintf("--port=%d", ServingPort), fmt.Sprintf("--model-server-port=%d", DecodeEnginePort),
			"--kv-connector=nixlv2", "--secure-serving=false",
		},
		Ports: []corev1.ContainerPort{{ContainerPort: ServingPort}},
		Env:   []corev1.EnvVar{podIP()},
	})
	return prefill, decode
}

// withRole is a replica's labels: the pool's, with app (when given) and the llm-d role.
func withRole(labels, selector map[string]string, role string) map[string]string {
	out := map[string]string{}
	maps.Copy(out, labels)
	maps.Copy(out, selector)
	out[LabelRole] = role
	return out
}

// engine moves a pool's vLLM container to port and has it hand KV caches over NIXL, reachable at
// the pod's own IP.
func engine(podSpec *corev1.PodSpec, port int32) {
	c := &podSpec.Containers[slices.IndexFunc(podSpec.Containers, func(c corev1.Container) bool { return c.Name == ContainerName })]
	if i := slices.Index(c.Args, "--port"); i >= 0 && i+1 < len(c.Args) {
		c.Args[i+1] = fmt.Sprint(port)
	}
	c.Args = append(c.Args, "--kv-transfer-config", kvTransferConfig)
	c.Ports = []corev1.ContainerPort{{ContainerPort: port}}
	if c.ReadinessProbe != nil && c.ReadinessProbe.HTTPGet != nil {
		c.ReadinessProbe.HTTPGet.Port = intstr.FromInt32(port)
	}
	c.Env = append(c.Env, podIP(), corev1.EnvVar{Name: "VLLM_NIXL_SIDE_CHANNEL_HOST", Value: "$(POD_IP)"})
}

func podIP() corev1.EnvVar {
	return corev1.EnvVar{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"}}}
}
