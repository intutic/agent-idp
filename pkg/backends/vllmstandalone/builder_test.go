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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

func testPool() *platformv1beta1.ModelPool {
	return &platformv1beta1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-pool", Namespace: "default"},
		Spec: platformv1beta1.ModelPoolSpec{
			BaseModel: "qwen-0.5b",
			Autoscaling: platformv1beta1.ModelPoolAutoscaling{
				MinReplicas: 0, MaxReplicas: 1, TargetQueueDepth: 4,
			},
		},
	}
}

func TestBuildDeployment_NeverZeroReplicas(t *testing.T) {
	pool := testPool() // MinReplicas: 0
	dep := BuildDeployment(pool, "vllm/vllm-openai-cpu:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("replicas = %v, want 1 (Standalone has no autoscaler; must not deploy zero pods)", dep.Spec.Replicas)
	}
}

func TestBuildDeployment_Identity(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "vllm/vllm-openai-cpu:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	if dep.Kind != "Deployment" || dep.APIVersion != "apps/v1" {
		t.Fatalf("TypeMeta = %s/%s, want Deployment/apps/v1 (SSA Apply needs this set explicitly)", dep.APIVersion, dep.Kind)
	}
	if dep.Name != "qwen-pool-standalone" || dep.Namespace != "default" {
		t.Fatalf("identity = %s/%s, want default/qwen-pool-standalone", dep.Namespace, dep.Name)
	}
}

// TestBuildDeployment_SetsResourceLimitsAndKVCacheBudget pins two real bugs found live
// (Aug 2026), right after the /dev/shm fix: (1) with no container memory limit set,
// vLLM's CPU backend auto-detected the whole NODE's memory and tried to reserve 92% of it
// by default, overshooting what was actually free ("Available memory on node 0
// (27.74/39.11 GiB) ... is less than desired"); (2) even after capping that with
// --gpu-memory-utilization, the fraction was STILL computed against the node's total
// memory, not this container's cgroup limit (0.5 x a 39GiB node = 19.5GiB, still far over
// a 4Gi container limit) — not a real fix, just a smaller version of the same bug, and one
// that silently varies with whatever host happens to run it. --kv-cache-memory-bytes sets
// an absolute, host-independent budget instead.
func TestBuildDeployment_SetsResourceLimitsAndKVCacheBudget(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "vllm/vllm-openai-cpu:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	container := dep.Spec.Template.Spec.Containers[0]

	if container.Resources.Limits.Memory().IsZero() {
		t.Fatal("container has no memory limit — vLLM's CPU backend will auto-detect the whole node's memory instead")
	}

	args := container.Args
	var sawKVCacheBudget bool
	for i, a := range args {
		if a == "--kv-cache-memory-bytes" && i+1 < len(args) {
			sawKVCacheBudget = true
		}
	}
	if !sawKVCacheBudget {
		t.Fatalf("args %v missing --kv-cache-memory-bytes (an absolute, host-independent budget)", args)
	}
}

// On a time-sliced or MPS GPU nothing caps a pod's memory: with gpuFraction each replica claims
// only its share, or the second engine on the GPU fails vLLM's free-memory check at start.
func TestBuildDeployment_TimesliceShare(t *testing.T) {
	for _, mode := range []string{"timeslice", "mps"} {
		pool := testPool()
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: mode, GPUFraction: "0.45", Count: 1}
		dep := BuildDeployment(pool, "vllm/vllm-openai:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
		c := dep.Spec.Template.Spec.Containers[0]
		if got := argAfter(c, "--gpu-memory-utilization"); got != "0.45" {
			t.Errorf("%s: --gpu-memory-utilization = %q in %v", mode, got, c.Args)
		}
		if a := dep.Spec.Template.Annotations["gpu-fraction"]; a != "" {
			t.Errorf("%s: KAI's gpu-fraction annotation %q on a node-shared GPU", mode, a)
		}
		if _, ok := c.Resources.Limits[hardware.GPUResourceName]; !ok {
			t.Errorf("%s: limits %v, want one shared GPU", mode, c.Resources.Limits)
		}
		pool.Spec.Hardware.GPUFraction = ""
		bare := BuildDeployment(pool, "vllm/vllm-openai:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
		if got := argAfter(bare.Spec.Template.Spec.Containers[0], "--gpu-memory-utilization"); got != "" {
			t.Errorf("%s without gpuFraction: --gpu-memory-utilization = %q", mode, got)
		}
	}
}

// A KAI share claims only its share of the GPU: the annotation KAI places it by, no whole GPU,
// and --gpu-memory-utilization at the share (vLLM checks free memory against it at start).
func TestBuildDeployment_KAIShare(t *testing.T) {
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "kai", GPUFraction: "0.5", Count: 1}
	dep := BuildDeployment(pool, "vllm/vllm-openai:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	if a := dep.Spec.Template.Annotations["gpu-fraction"]; a != "0.5" {
		t.Errorf("gpu-fraction annotation = %q", a)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if _, ok := c.Resources.Limits[hardware.GPUResourceName]; ok {
		t.Errorf("limits %v: KAI refuses a share beside a whole GPU", c.Resources.Limits)
	}
	if got := argAfter(c, "--gpu-memory-utilization"); got != "0.5" {
		t.Errorf("--gpu-memory-utilization = %q in %v", got, c.Args)
	}
	// Where KAI caps the share's memory (HamiCore), vLLM sees only its share: its default applies.
	isolated := BuildDeployment(pool, "vllm/vllm-openai:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), true)
	if got := argAfter(isolated.Spec.Template.Spec.Containers[0], "--gpu-memory-utilization"); got != "" {
		t.Errorf("memory-isolated share: --gpu-memory-utilization = %q", got)
	}
	// Nor the fixed KV budget, which overflows a small capped share (live on an L4 at 0.15).
	if got := argAfter(isolated.Spec.Template.Spec.Containers[0], "--kv-cache-memory-bytes"); got != "" {
		t.Errorf("memory-isolated share: --kv-cache-memory-bytes = %q", got)
	}
	if got := argAfter(isolated.Spec.Template.Spec.Containers[0], "--max-num-seqs"); got != "128" {
		t.Errorf("memory-isolated half share: --max-num-seqs = %q", got)
	}
	if got := argAfter(c, "--kv-cache-memory-bytes"); got != kvCacheMemoryBytes {
		t.Errorf("uncapped share: --kv-cache-memory-bytes = %q", got)
	}
}

// TestBuildDeployment_MountsSharedMemory pins a real bug found live (Aug 2026): with no
// /dev/shm volume, vLLM's multiprocess engine fails at startup ("Insufficient space in
// /dev/shm: 160 MiB required, 64 MiB free") against Kubernetes' default 64MiB tmpfs, even
// for a 0.5B model on CPU.
func TestBuildDeployment_MountsSharedMemory(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "vllm/vllm-openai-cpu:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)

	container := dep.Spec.Template.Spec.Containers[0]
	var mounted bool
	for _, vm := range container.VolumeMounts {
		if vm.Name == shmVolumeName && vm.MountPath == shmMountPath {
			mounted = true
		}
	}
	if !mounted {
		t.Fatalf("container.VolumeMounts = %v, want a mount for %s at %s",
			container.VolumeMounts, shmVolumeName, shmMountPath)
	}

	var found bool
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name != shmVolumeName {
			continue
		}
		found = true
		if v.EmptyDir == nil || v.EmptyDir.Medium != "Memory" {
			t.Fatalf("volume %s = %+v, want EmptyDir with Medium=Memory", shmVolumeName, v)
		}
	}
	if !found {
		t.Fatalf("Spec.Template.Spec.Volumes = %v, missing %s", dep.Spec.Template.Spec.Volumes, shmVolumeName)
	}
}

func TestBuildDeployment_ModelArgs(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "vllm/vllm-openai-cpu:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	container := dep.Spec.Template.Spec.Containers[0]
	args := container.Args
	found := map[string]bool{}
	for i, a := range args {
		if a == "--model" && i+1 < len(args) && args[i+1] == "Qwen/Qwen2.5-0.5B-Instruct" {
			found["model"] = true
		}
		if a == "--served-model-name" && i+1 < len(args) && args[i+1] == "qwen-0.5b" {
			found["served-model-name"] = true
		}
	}
	if !found["model"] {
		t.Fatalf("args %v missing --model Qwen/Qwen2.5-0.5B-Instruct", args)
	}
	if !found["served-model-name"] {
		t.Fatalf("args %v missing --served-model-name qwen-0.5b (the pool-facing name, not the raw HF ref)", args)
	}
}

func TestBuildService_MatchesDeploymentSelector(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "img", modelsync.Plan(pool, "artifact", "", "ref", modelsync.Options{}), false)
	svc := BuildService(pool)

	if svc.Kind != "Service" || svc.APIVersion != "v1" {
		t.Fatalf("TypeMeta = %s/%s, want Service/v1", svc.APIVersion, svc.Kind)
	}
	for k, v := range svc.Spec.Selector {
		if dep.Spec.Template.Labels[k] != v {
			t.Fatalf("Service selector %s=%s does not match Deployment pod template labels %v", k, v, dep.Spec.Template.Labels)
		}
	}
}

func TestEndpoint(t *testing.T) {
	pool := testPool()
	got := Endpoint(pool)
	want := "http://qwen-pool-standalone.default.svc.cluster.local:8000/v1"
	if got != want {
		t.Fatalf("Endpoint() = %q, want %q", got, want)
	}
}

// TestBuildDeployment_GPUFromHardware pins the M8b change that made the Standalone path read
// spec.hardware at all: an accelerated pool requests the GPU and tolerates the GPU-node taint;
// a pool without one is byte-identical to before (no GPU resource, no toleration).
func TestBuildDeployment_GPUFromHardware(t *testing.T) {
	plain := BuildDeployment(testPool(), "vllm/vllm-openai-cpu:v0.31.0",
		modelsync.Plan(testPool(), "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	if _, has := plain.Spec.Template.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]; has || len(plain.Spec.Template.Spec.Tolerations) != 0 {
		t.Fatal("a pool without hardware must not request a GPU or carry a GPU toleration")
	}
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
	gpu := BuildDeployment(pool, "vllm/vllm-openai:v0.31.0", modelsync.Plan(pool, "artifact", "", "Qwen/Qwen2.5-0.5B-Instruct", modelsync.Options{}), false)
	if got := gpu.Spec.Template.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]; got.Value() != 1 {
		t.Errorf("nvidia.com/gpu limit = %v, want 1", got)
	}
	if len(gpu.Spec.Template.Spec.Tolerations) != 1 {
		t.Errorf("tolerations = %+v, want the GPU-node toleration", gpu.Spec.Template.Spec.Tolerations)
	}
}
