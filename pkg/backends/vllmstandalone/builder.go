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

// Package vllmstandalone builds a plain Kubernetes Deployment+Service running vLLM's own
// OpenAI-compatible server directly — no Ray, no KubeRay — selected by
// ModelPool.spec.serving.mode=Standalone. This is the one CPU-testable, real-token
// serving path on kind (the official vllm/vllm-openai-cpu image runs a small model like
// Qwen2.5-0.5B on ordinary CPU/RAM); the RayService/Ray-Serve-LLM path (pkg/ray) targets
// production GPU serving and is only structurally verifiable on kind, not exercisable
// with real inference (see the implementation plan's M8/M12 split).
//
// Unlike pkg/ray and pkg/kagent, these are built as TYPED corev1/appsv1 objects, not
// unstructured maps — D5's SSA-discipline concern (a typed struct's zero-valued optional
// fields claiming ownership of fields an upstream controller's own defaulting manages)
// does not apply here, because there is no upstream controller: apps/v1 Deployment and
// v1 Service are core Kubernetes types this operator is the sole owner of, the same
// precedent as the guardian ConfigMap/Secret in internal/controller/sandbox_agentsandbox.go.
// TypeMeta must still be set explicitly on both, though: an SSA Patch body for a typed
// object IS its own serialized JSON, so an empty Kind/APIVersion produces an invalid patch
// (see internal/controller/ssa.go's Applier.Apply doc for the fuller explanation — the
// same live-caught gotcha this mirrors).
package vllmstandalone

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

// hfHomePath keeps vLLM's own Hugging Face cache on the pool's model volume, so a pool that
// loads a repo id the engine fetches itself keeps the download across restarts when the
// volume is the pool's PVC.
const hfHomePath = modelsync.CacheMountPath + "/hf-cache"

// ServingPort is the port vLLM's OpenAI-compatible server listens on.
const ServingPort = 8000

// ContainerName is the vLLM container's name within the built pod template.
const ContainerName = "vllm"

// appLabel/jsonKeyApp back this backend's pod selector.
const appLabelKey = "app"

// shmVolumeName/shmMountPath/shmSizeLimitValue back the /dev/shm fix documented on
// BuildDeployment's container — see that doc comment for the live-caught failure this
// avoids. 1Gi covers the single-process shape this Standalone engine serves (one replica,
// no tensor parallelism — vLLM's shared memory here is its multiprocessing IPC, not model
// weights); tensor-parallel serving is the RayService engine's job (pkg/ray), whose workers
// size their own.
const (
	shmVolumeName     = "shm"
	shmMountPath      = "/dev/shm"
	shmSizeLimitValue = "1Gi"
)

// containerCPULimit/containerMemoryLimit size the vLLM container for a small (<1B param)
// CPU-inference model — enough headroom over shmSizeLimitValue and kvCacheMemoryBytes'
// reservation for the process itself, model weights (~1GiB for Qwen2.5-0.5B), the OS page
// cache during model load, and vLLM's own overhead. kvCacheMemoryBytes (2GiB) is passed as
// --kv-cache-memory-bytes, an ABSOLUTE budget — see BuildDeployment's doc for why the
// fraction-of-detected-memory flag it replaces isn't portable across hosts.
//
// GOTCHA (verified live, Aug 2026): a 4Gi container limit still OOMKilled (exit 137) even
// with the KV cache correctly capped at 2GiB — vLLM's process itself, the ~1GiB of model
// weights, torch's compilation cache, and general Python/torch overhead pushed peak usage
// over 4Gi during warmup. 8Gi gave comfortable headroom above the 2GiB KV cache budget.
const (
	containerCPULimit    = "2"
	containerMemoryLimit = "8Gi"
	kvCacheMemoryBytes   = "2147483648" // 2GiB
)

// DeploymentName/ServiceName are deterministic, derived from the owning ModelPool.
func DeploymentName(pool *platformv1beta1.ModelPool) string { return pool.Name + "-standalone" }
func ServiceName(pool *platformv1beta1.ModelPool) string    { return pool.Name + "-standalone" }

// Endpoint returns the in-cluster, OpenAI-compatible base URL this pool resolves to once
// its Deployment is ready.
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

// BuildDeployment renders the vLLM server Deployment for pool. When pool.Spec.Hardware names a
// GPU, the container requests it and tolerates the GPU-node taint (pkg/backends/hardware);
// the CPU sizing constants below still apply to the container's host-side memory, and
// --kv-cache-memory-bytes stays as the absolute budget (on a GPU it caps the device KV cache
// the same way — vLLM treats the flag identically for both). load is the model's load plan
// (pkg/backends/modelsync): an onboarded artifact is mirrored from the model store into the
// pool's model volume by an init container and load.Ref is that local directory; otherwise
// load.Ref is the source reference vLLM fetches itself. aliases are further names the server
// answers to besides spec.baseModel (a canary pool also serves its primary's). memoryIsolated says
// a KAI GPU share's memory is capped where it runs (KAI's HamiCore mode): vLLM then sees only its
// share and keeps its default utilization of what it sees.
func BuildDeployment(pool *platformv1beta1.ModelPool, image string, load modelsync.Load, memoryIsolated bool, aliases ...string) *appsv1.Deployment {
	// With an autoscaler (autoscaling.maxReplicas above the floor) the HorizontalPodAutoscaler owns
	// the replica count, and the Deployment leaves it unset so the operator's apply never resets it.
	var replicas *int32
	if !pool.Spec.Autoscaling.StandaloneHPA() {
		replicas = ptr.To(pool.Spec.Autoscaling.StandaloneReplicas())
	}

	memoryLimit := resource.MustParse(containerMemoryLimit)
	cpuLimit := resource.MustParse(containerCPULimit)
	served := append([]string{"--served-model-name", pool.Spec.BaseModel}, aliases...)
	container := corev1.Container{
		Name:  ContainerName,
		Image: image,
		Args: []string{
			"--model", load.Ref,
			"--port", fmt.Sprintf("%d", ServingPort),
			// vLLM's CPU backend's default (--gpu-memory-utilization, yes that flag name
			// even on CPU) sizes the KV cache as a FRACTION of detected memory — verified
			// live (Aug 2026) that "detected" means the NODE's total physical memory, not
			// this container's cgroup limit: with no override, it tried to reserve 92% of
			// the whole node and failed outright; even after capping the fraction, it
			// computed its target against node-total again (e.g. 0.5 x 39GiB node = 19.5GiB,
			// still far over this container's memory limit) — a value that silently swings
			// with whatever machine happens to run this, not a real fix. --kv-cache-memory-
			// bytes sets an ABSOLUTE budget instead, portable across hosts regardless of
			// total node memory.
			"--kv-cache-memory-bytes", kvCacheMemoryBytes,
		},
		Env:   []corev1.EnvVar{{Name: "HF_HOME", Value: hfHomePath}},
		Ports: []corev1.ContainerPort{{ContainerPort: ServingPort}},
		// vLLM's multiprocess engine needs real shared memory for its inter-process ring
		// buffer — verified live (Aug 2026): with no volume here, Kubernetes' default
		// /dev/shm tmpfs is 64MiB, and vLLM failed at startup with "Insufficient space in
		// /dev/shm: 160 MiB required, 64 MiB free", even for a 0.5B model on CPU. Standard
		// fix (matches vLLM's own Docker docs recommendation of --shm-size/--ipc=host,
		// translated to the Kubernetes equivalent): an explicit medium=Memory emptyDir.
		VolumeMounts: []corev1.VolumeMount{{Name: shmVolumeName, MountPath: shmMountPath}, modelsync.Mount()},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: memoryLimit},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: memoryLimit},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(ServingPort)},
			},
			InitialDelaySeconds: 10,
			PeriodSeconds:       5,
			FailureThreshold:    60, // real model download+load on CPU can take minutes
		},
	}
	container.Args = append(container.Args, served...)

	shmSizeLimit := resource.MustParse(shmSizeLimitValue)
	podSpec := corev1.PodSpec{
		Containers: []corev1.Container{container},
		Volumes: []corev1.Volume{{
			Name: shmVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory, SizeLimit: &shmSizeLimit,
				},
			},
		}},
	}
	load.Attach(&podSpec)
	hardware.Apply(&podSpec, &podSpec.Containers[0], pool.Spec.Hardware)
	// On a share whose memory nothing caps (KAI's without HamiCore, a time-sliced or MPS GPU with a
	// gpuFraction), vLLM must claim only its share: at start it checks that free GPU memory covers
	// --gpu-memory-utilization of the whole GPU (0.9 by default), which a second pod would fail.
	if share := hardware.MemoryShare(pool.Spec.Hardware, memoryIsolated); share != "" {
		podSpec.Containers[0].Args = append(podSpec.Containers[0].Args, "--gpu-memory-utilization", share)
	}
	// Where the share's memory is capped, the fixed KV budget can exceed it (0.15 of an L4 is
	// 3.4 GiB, which the weights and 2 GiB of cache overflow): vLLM sizes the cache from what it
	// sees. Its sampler's warm-up needs batch x vocabulary floats beyond that, more than the 10%
	// it leaves of a small share (256 x Qwen's 152k = 150 MiB a copy, live on that L4), so a share
	// takes its fraction of vLLM's default batch of 256.
	if hardware.KAIShare(pool.Spec.Hardware) && memoryIsolated {
		args := podSpec.Containers[0].Args
		for i := range args {
			if args[i] == "--kv-cache-memory-bytes" {
				args = append(args[:i:i], args[i+2:]...)
				break
			}
		}
		fraction, _ := strconv.ParseFloat(pool.Spec.Hardware.GPUFraction, 64) // validated by the CRD
		podSpec.Containers[0].Args = append(args, "--max-num-seqs", strconv.Itoa(max(8, int(256*fraction))))
	}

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

// BuildService renders the ClusterIP Service fronting the vLLM Deployment.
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
