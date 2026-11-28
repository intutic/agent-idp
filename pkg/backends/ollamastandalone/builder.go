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

// Package ollamastandalone builds a plain Kubernetes Deployment+Service running Ollama's
// server — selected by ModelPool.spec.serving.mode=Standalone, engine=ollama. Ollama serves
// GGUF models from its own library or from any Hugging Face GGUF repository, on CPU or GPU,
// with no compilation step: a 0.5B model pulls in seconds and answers in under a second on a
// laptop, which makes this the real-token serving path a kind cluster can gate on every run
// (vLLM's CPU build needs minutes of JIT warm-up; SGLang has no arm64 CPU image).
//
// Typed corev1/appsv1 objects, like the vLLM and SGLang builders — see
// pkg/backends/vllmstandalone's package doc for why that is fine here and why TypeMeta is
// set explicitly.
package ollamastandalone

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

// ServingPort is the port Ollama listens on; its OpenAI-compatible API is under /v1.
const ServingPort = 11434

// ContainerName is the Ollama container's name within the built pod template.
const ContainerName = "ollama"

const appLabelKey = "app"

// ollamaStorePath is where Ollama keeps its own model blobs (OLLAMA_MODELS): on the pool's
// model volume (pkg/backends/modelsync), so a pulled library model survives a restart when the
// volume is the pool's PVC.
const ollamaStorePath = modelsync.CacheMountPath + "/ollama"

// containerCPULimit/containerMemoryLimit size the container for a small (≤1B parameter,
// 4-bit) GGUF model on CPU: Ollama itself is ~200 MiB, the model ~400 MiB–1 GiB resident, and
// the pull needs page cache. Measured 661 MiB RSS with qwen2.5:0.5b (Slice 0 spike).
const (
	containerCPULimit    = "2"
	containerMemoryLimit = "4Gi"
)

// DeploymentName/ServiceName are deterministic, derived from the owning ModelPool — the same
// "-standalone" suffix as the other engines, so switching engines replaces the Deployment in
// place.
func DeploymentName(pool *platformv1beta1.ModelPool) string { return pool.Name + "-standalone" }
func ServiceName(pool *platformv1beta1.ModelPool) string    { return pool.Name + "-standalone" }

// Endpoint returns the in-cluster, OpenAI-compatible base URL this pool resolves to once its
// Deployment is ready.
func Endpoint(pool *platformv1beta1.ModelPool) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", ServiceName(pool), pool.Namespace, ServingPort)
}

func selectorLabels(pool *platformv1beta1.ModelPool) map[string]string {
	return map[string]string{appLabelKey: DeploymentName(pool)}
}

// podLabels are the selector labels plus the pool label every engine's serving pods carry
// (platformv1beta1.LabelModelPool), which the router's egress policy and the pool's own
// NetworkPolicy select. Not part of the selector: a Deployment's selector is immutable.
func podLabels(pool *platformv1beta1.ModelPool) map[string]string {
	labels := selectorLabels(pool)
	labels[platformv1beta1.LabelModelPool] = pool.Name
	return labels
}

// ModelRef maps a ModelArtifact source reference to what `ollama pull` takes: an Ollama
// library name ("qwen2.5:0.5b") passes through; a Hugging Face repo id ("Qwen/Qwen2.5-0.5B-
// Instruct-GGUF", optionally ":<quant>") becomes Ollama's "hf.co/<repo>[:<quant>]" form,
// which pulls the repo's GGUF file directly.
func ModelRef(sourceType, ref string) string {
	if sourceType == "huggingface" && strings.Contains(ref, "/") && !strings.HasPrefix(ref, "hf.co/") {
		return "hf.co/" + ref
	}
	return ref
}

// startScript runs the server and, once the API answers, makes the model addressable under
// the pool's baseModel name — the same --served-model-name the vLLM and SGLang builders pass:
// an artifact synced from the model store (OLLAMA_MODEL_DIR, a directory holding one GGUF
// file) is imported with `ollama create` from a generated Modelfile; a library model is
// pulled and copied (`ollama cp`). The readiness probe below is `ollama show <baseModel>`,
// which only succeeds once that name exists, so the pod is Ready exactly when the model is
// loaded and addressable.
const startScript = `set -e
ollama serve &
pid=$!
until ollama list >/dev/null 2>&1; do sleep 1; done
if [ -n "$OLLAMA_MODEL_DIR" ]; then
  gguf=$(find "$OLLAMA_MODEL_DIR" -maxdepth 2 -name '*.gguf' | head -n 1)
  [ -n "$gguf" ] || { echo "no .gguf file under $OLLAMA_MODEL_DIR" >&2; exit 1; }
  printf 'FROM %s\n' "$gguf" > /tmp/Modelfile
  ollama create "$OLLAMA_SERVED_MODEL" -f /tmp/Modelfile
else
  ollama pull "$OLLAMA_PULL_MODEL"
  ollama cp "$OLLAMA_PULL_MODEL" "$OLLAMA_SERVED_MODEL"
fi
wait $pid`

// BuildDeployment renders the Ollama server Deployment for pool. load is the model's load
// plan (pkg/backends/modelsync): a store artifact is mirrored into the model volume and
// imported from there; otherwise load.Ref is what `ollama pull` fetches (see ModelRef).
// pool.Spec.BaseModel is the name it is served under. When pool.Spec.Hardware names a GPU,
// the container requests it (pkg/backends/hardware) and Ollama uses it on its own.
func BuildDeployment(pool *platformv1beta1.ModelPool, image string, load modelsync.Load) *appsv1.Deployment {
	// With an autoscaler (autoscaling.maxReplicas above the floor) the HorizontalPodAutoscaler owns
	// the replica count, and the Deployment leaves it unset so the operator's apply never resets it.
	var replicas *int32
	if !pool.Spec.Autoscaling.StandaloneHPA() {
		replicas = ptr.To(pool.Spec.Autoscaling.StandaloneReplicas())
	}
	memoryLimit := resource.MustParse(containerMemoryLimit)
	cpuLimit := resource.MustParse(containerCPULimit)
	container := corev1.Container{
		Name:    ContainerName,
		Image:   image,
		Command: []string{"/bin/sh", "-c", startScript},
		Env: []corev1.EnvVar{
			{Name: "OLLAMA_HOST", Value: fmt.Sprintf("0.0.0.0:%d", ServingPort)},
			{Name: "OLLAMA_MODELS", Value: ollamaStorePath},
			// Keep the model resident: the pool exists to answer, not to reload per request.
			{Name: "OLLAMA_KEEP_ALIVE", Value: "-1"},
			{Name: "OLLAMA_SERVED_MODEL", Value: pool.Spec.BaseModel},
		},
		Ports:        []corev1.ContainerPort{{ContainerPort: ServingPort}},
		VolumeMounts: []corev1.VolumeMount{modelsync.Mount()},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: memoryLimit},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: memoryLimit},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"ollama", "show", pool.Spec.BaseModel}},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       5,
			FailureThreshold:    120, // a pull from the internet: minutes for a multi-GB model
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromInt32(ServingPort)},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       30,
		},
	}

	if load.Synced() {
		container.Env = append(container.Env, corev1.EnvVar{Name: "OLLAMA_MODEL_DIR", Value: load.Ref})
	} else {
		container.Env = append(container.Env, corev1.EnvVar{Name: "OLLAMA_PULL_MODEL", Value: load.Ref})
	}

	podSpec := corev1.PodSpec{Containers: []corev1.Container{container}}
	load.Attach(&podSpec)
	hardware.Apply(&podSpec, &podSpec.Containers[0], pool.Spec.Hardware)

	labels := selectorLabels(pool)
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: DeploymentName(pool), Namespace: pool.Namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels(pool),
				Annotations: hardware.PodAnnotations(pool.Spec.Hardware)}, Spec: podSpec},
		},
	}
}

// BuildService renders the ClusterIP Service fronting the Ollama Deployment.
func BuildService(pool *platformv1beta1.ModelPool) *corev1.Service {
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: ServiceName(pool), Namespace: pool.Namespace},
		Spec: corev1.ServiceSpec{
			Selector: selectorLabels(pool),
			Ports:    []corev1.ServicePort{{Port: ServingPort, TargetPort: intstr.FromInt32(ServingPort)}},
		},
	}
}
