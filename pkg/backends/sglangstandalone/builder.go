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

// Package sglangstandalone builds a plain Kubernetes Deployment+Service running SGLang's own
// OpenAI-compatible server (python3 -m sglang.launch_server), selected by
// ModelPool.spec.serving.mode=Standalone + spec.serving.engine=sglang. It mirrors
// pkg/backends/vllmstandalone's shape exactly — same typed corev1/appsv1 objects, same
// explicit TypeMeta for SSA, same "-standalone" object names and app= label — so the
// ModelPool reconciler switches on the engine and nothing else, and switching a live pool's
// engine replaces the container in place instead of leaving two Deployments behind.
//
// What differs from vLLM, verified against SGLang v0.5.20 (2026-09-22):
//
//   - The flags: --model-path (not --model), --mem-fraction-static (a fraction of the
//     device's memory, not an absolute byte budget), --port defaults to 30000.
//   - Readiness: GET /ready answers 200 only once the tokenizer manager is Up and runs NO
//     inference; /health and /health_generate both run a one-token generation on every call
//     by default, so probing them would generate a token every period. /ready is the probe.
//   - Startup: SGLang captures CUDA graphs and runs its warmup BEFORE the server reports Up,
//     so vLLM's trap — "Ready" long before the first request finishes compiling — does not
//     exist here. Cold start is model download + load + capture, all before /ready flips.
//   - Images: lmsysorg/sglang:vX.Y.Z is the CUDA build (multi-arch, but the arm64 half is
//     CUDA for Grace, not a CPU build); the CPU build is the separate -xeon tag, amd64 only,
//     tuned for Intel AMX and merely functional on other x86. There is no arm64 CPU image,
//     which is why the kind lane on Apple silicon cannot run this engine's token round-trip.
//   - /dev/shm: SGLang's multiprocess runtime wants more than vLLM's 1Gi; 2Gi here.
package sglangstandalone

import (
	"fmt"
	"strconv"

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

// ServingPort is the port SGLang's server listens on — its own default, kept rather than
// remapped to vLLM's 8000 so pod logs and the Service agree with SGLang's documentation.
const ServingPort = 30000

// ContainerName is the SGLang container's name within the built pod template.
const ContainerName = "sglang"

const appLabelKey = "app"

const (
	shmVolumeName     = "shm"
	shmMountPath      = "/dev/shm"
	shmSizeLimitValue = "2Gi"

	// hfCacheMountPath keeps SGLang's Hugging Face cache on the pool's model volume.
	hfCacheMountPath = modelsync.CacheMountPath + "/hf-cache"
)

// Container sizing per device class. GPU: the model lives on the device; host memory holds
// the Python runtime, the tokenizer and the weights while they stream in (Qwen2.5-0.5B..7B
// bf16 is 1..14GiB). The GPU limits are sized for the smallest L4 shape, g2-standard-4
// (4 vCPU, 16GiB, of which ~13GiB is allocatable after the kubelet and system pods): caught
// on the M8b lane (2026-09-23) that the first cut asked for 4 CPU / 16Gi, which no such node
// can ever schedule — sizing has to fit the node the accelerator ships with. CPU: SGLang's
// CPU engine holds weights and KV cache in host memory, so the limit is what
// --mem-fraction-static is sized against — see memFractionCPU.
const (
	gpuCPULimit    = "2"
	gpuMemoryLimit = "10Gi"
	cpuCPULimit    = "2"
	cpuMemoryLimit = "8Gi"
	// memFractionGPU leaves SGLang room for activations and CUDA graphs on a 24GiB device
	// (SGLang's own derivation lands near 0.7 for that bracket); memFractionCPU is the share
	// of the CONTAINER's memory limit — SGLang sizes the fraction against the host's memory
	// when it cannot see a device, the same class of trap as vLLM's --gpu-memory-utilization
	// (see vllmstandalone), so on CPU the fraction must be set explicitly and low.
	memFractionGPU = "0.70"
	memFractionCPU = "0.35"
)

// DeploymentName/ServiceName are deterministic, derived from the owning ModelPool, and
// deliberately identical to vllmstandalone's so an engine switch is an in-place update.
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

// BuildDeployment renders the SGLang server Deployment for pool. load is the model's load
// plan (pkg/backends/modelsync): the mirrored local directory or the source reference,
// passed to --model-path, exactly as vllmstandalone does. The device
// is read from pool.Spec.Hardware: an accelerated pool gets the GPU request, the GPU-node
// toleration and GPU sizing; anything else is treated as CPU (which also requires a CPU
// image, the caller's responsibility — see the package doc).
// memoryIsolated says a KAI GPU share's memory is capped where it runs (KAI's HamiCore mode), so
// SGLang sees only its share and sizes itself as usual.
func BuildDeployment(pool *platformv1beta1.ModelPool, image string, load modelsync.Load, memoryIsolated bool) *appsv1.Deployment {
	// With an autoscaler (autoscaling.maxReplicas above the floor) the HorizontalPodAutoscaler owns
	// the replica count, and the Deployment leaves it unset so the operator's apply never resets it.
	var replicas *int32
	if !pool.Spec.Autoscaling.StandaloneHPA() {
		replicas = ptr.To(pool.Spec.Autoscaling.StandaloneReplicas())
	}

	gpu := hardware.Accelerated(pool.Spec.Hardware)
	cpuLimit, memoryLimit, memFraction := cpuCPULimit, cpuMemoryLimit, memFractionCPU
	if gpu {
		cpuLimit, memoryLimit, memFraction = gpuCPULimit, gpuMemoryLimit, memFractionGPU
	}
	// SGLang sizes itself as a share of the whole GPU it sees: on a KAI share whose memory nothing
	// caps, of that share only, since nothing isolates the memory the pods beside it use.
	if hardware.KAIShare(pool.Spec.Hardware) && !memoryIsolated {
		share, _ := strconv.ParseFloat(pool.Spec.Hardware.GPUFraction, 64) // the CRD's pattern makes it 0.001-0.999
		gpuShare, _ := strconv.ParseFloat(memFractionGPU, 64)
		memFraction = strconv.FormatFloat(gpuShare*share, 'f', 3, 64)
	}
	args := []string{
		"--model-path", load.Ref,
		"--served-model-name", pool.Spec.BaseModel,
		"--host", "0.0.0.0",
		"--port", fmt.Sprintf("%d", ServingPort),
		"--mem-fraction-static", memFraction,
	}
	if pool.Spec.Autoscaling.ScalesOnQueueDepth() {
		// SGLang serves /metrics only when asked; the pool's ScaledObject reads its queue there.
		args = append(args, "--enable-metrics")
	}
	if !gpu {
		// SGLang's documented CPU invocation (docs.sglang.io/platforms/cpu_server): the CPU
		// engine, and no overlap scheduling, which is a GPU-only optimisation there.
		args = append(args, "--device", "cpu", "--disable-overlap-schedule")
	}

	cpuQty, memQty := resource.MustParse(cpuLimit), resource.MustParse(memoryLimit)
	container := corev1.Container{
		Name:    ContainerName,
		Image:   image,
		Command: []string{"python3", "-m", "sglang.launch_server"},
		Args:    args,
		Env:     []corev1.EnvVar{{Name: "HF_HOME", Value: hfCacheMountPath}},
		Ports:   []corev1.ContainerPort{{ContainerPort: ServingPort}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: shmVolumeName, MountPath: shmMountPath},
			modelsync.Mount(),
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: cpuQty, corev1.ResourceMemory: memQty},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuQty, corev1.ResourceMemory: memQty},
		},
		// /ready: 200 only once the tokenizer manager reports Up, no inference. Not /health:
		// that generates a token per probe by default. No liveness probe at all — killing a
		// server mid model-load because it has not answered yet is the classic self-inflicted
		// crash loop for any engine with a multi-minute cold start.
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromInt32(ServingPort)},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       10,
			FailureThreshold:    90, // 15 minutes: download + load + CUDA graph capture, all before /ready
		},
	}

	shmSizeLimit := resource.MustParse(shmSizeLimitValue)
	podSpec := corev1.PodSpec{
		Containers: []corev1.Container{container},
		Volumes: []corev1.Volume{
			{Name: shmVolumeName, VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &shmSizeLimit},
			}},
		},
	}
	// The model volume (pkg/backends/modelsync): the synced artifact and, via HF_HOME below,
	// SGLang's own download cache — the pool's PVC when spec.storage.cache is set.
	load.Attach(&podSpec)
	hardware.Apply(&podSpec, &podSpec.Containers[0], pool.Spec.Hardware)

	labels := selectorLabels(pool)
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: DeploymentName(pool), Namespace: pool.Namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels(pool), Annotations: podAnnotations(pool)}, Spec: podSpec},
		},
	}
}

// BuildService renders the ClusterIP Service fronting the SGLang Deployment.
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

// podAnnotations are the pod's hardware annotations (a KAI GPU share), and Prometheus's scrape of
// the engine's /metrics when the pool scales on its queue (autoscaling.metric QueueDepth): its
// KEDA ScaledObject queries what Prometheus scraped.
func podAnnotations(pool *platformv1beta1.ModelPool) map[string]string {
	a := hardware.PodAnnotations(pool.Spec.Hardware)
	if !pool.Spec.Autoscaling.ScalesOnQueueDepth() {
		return a
	}
	if a == nil {
		a = map[string]string{}
	}
	a["prometheus.io/scrape"], a["prometheus.io/port"], a["prometheus.io/path"] = "true", fmt.Sprint(ServingPort), "/metrics"
	return a
}
