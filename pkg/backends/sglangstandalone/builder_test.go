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

package sglangstandalone

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

const (
	cpuImage = "lmsysorg/sglang:v0.5.21-xeon"
	gpuImage = "lmsysorg/sglang:v0.5.21"
	modelRef = "Qwen/Qwen2.5-0.5B-Instruct"
)

func testPool() *platformv1beta1.ModelPool {
	return &platformv1beta1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-pool", Namespace: "default"},
		Spec: platformv1beta1.ModelPoolSpec{
			BaseModel:   "qwen-0.5b",
			Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 0, MaxReplicas: 1, TargetQueueDepth: 4},
			Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineSGLang},
		},
	}
}

func argAfter(args []string, flag string) string {
	i := slices.Index(args, flag)
	if i < 0 || i+1 >= len(args) {
		return ""
	}
	return args[i+1]
}

func TestBuildDeployment_IdentityMatchesVLLMShape(t *testing.T) {
	dep := BuildDeployment(testPool(), cpuImage, modelsync.Plan(testPool(), "artifact", "", modelRef, modelsync.Options{}), false)
	if dep.Kind != "Deployment" || dep.APIVersion != "apps/v1" {
		t.Fatalf("TypeMeta = %s/%s, want Deployment/apps/v1 (SSA Apply needs this set explicitly)", dep.APIVersion, dep.Kind)
	}
	// The same name and selector as vllmstandalone, on purpose: switching engines must update
	// the one Deployment in place, and the M8 e2e greps pods by app=<pool>-standalone.
	if dep.Name != "qwen-pool-standalone" || dep.Spec.Template.Labels["app"] != "qwen-pool-standalone" {
		t.Fatalf("name/label = %s/%s, want qwen-pool-standalone", dep.Name, dep.Spec.Template.Labels["app"])
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("replicas = %v, want 1 (never zero pods)", dep.Spec.Replicas)
	}
}

func TestBuildDeployment_CPUArgsAndProbe(t *testing.T) {
	dep := BuildDeployment(testPool(), cpuImage, modelsync.Plan(testPool(), "artifact", "", modelRef, modelsync.Options{}), false)
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Name != ContainerName || c.Image != cpuImage {
		t.Fatalf("container = %s/%s", c.Name, c.Image)
	}
	if got := c.Command; !slices.Equal(got, []string{"python3", "-m", "sglang.launch_server"}) {
		t.Errorf("command = %v", got)
	}
	if argAfter(c.Args, "--model-path") != modelRef {
		t.Errorf("--model-path = %q (SGLang's flag is --model-path, not vLLM's --model): %v", argAfter(c.Args, "--model-path"), c.Args)
	}
	if argAfter(c.Args, "--served-model-name") != "qwen-0.5b" || argAfter(c.Args, "--port") != "30000" {
		t.Errorf("served-model-name/port args wrong: %v", c.Args)
	}
	if argAfter(c.Args, "--mem-fraction-static") != memFractionCPU {
		t.Errorf("--mem-fraction-static = %q, want the CPU fraction %s", argAfter(c.Args, "--mem-fraction-static"), memFractionCPU)
	}
	if !slices.Contains(c.Args, "--device") || argAfter(c.Args, "--device") != "cpu" || !slices.Contains(c.Args, "--disable-overlap-schedule") {
		t.Errorf("CPU path must pass --device cpu --disable-overlap-schedule: %v", c.Args)
	}
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet.Path != "/ready" || c.ReadinessProbe.HTTPGet.Port.IntValue() != ServingPort {
		t.Errorf("readiness probe must be GET /ready on %d (no inference), got %+v", ServingPort, c.ReadinessProbe)
	}
	if c.LivenessProbe != nil {
		t.Error("no liveness probe: it would kill the server during a multi-minute model load")
	}
	if _, has := c.Resources.Limits[hardware.GPUResourceName]; has {
		t.Error("CPU path must not request a GPU")
	}
	if c.Resources.Limits.Memory().String() != cpuMemoryLimit {
		t.Errorf("memory limit = %s, want %s", c.Resources.Limits.Memory().String(), cpuMemoryLimit)
	}
}

func TestBuildDeployment_GPUPath(t *testing.T) {
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
	dep := BuildDeployment(pool, gpuImage, modelsync.Plan(pool, "artifact", "", modelRef, modelsync.Options{}), false)
	c := dep.Spec.Template.Spec.Containers[0]
	if slices.Contains(c.Args, "--device") {
		t.Errorf("GPU path must not force --device cpu: %v", c.Args)
	}
	if argAfter(c.Args, "--mem-fraction-static") != memFractionGPU {
		t.Errorf("--mem-fraction-static = %q, want %s", argAfter(c.Args, "--mem-fraction-static"), memFractionGPU)
	}
	if got := c.Resources.Limits[hardware.GPUResourceName]; got.Value() != 1 {
		t.Errorf("nvidia.com/gpu limit = %v, want 1", got)
	}
	if c.Resources.Limits.Memory().String() != gpuMemoryLimit {
		t.Errorf("memory limit = %s, want %s", c.Resources.Limits.Memory().String(), gpuMemoryLimit)
	}
	if len(dep.Spec.Template.Spec.Tolerations) != 1 || dep.Spec.Template.Spec.Tolerations[0].Key != "nvidia.com/gpu" {
		t.Errorf("GPU pods need the nvidia.com/gpu toleration, got %+v", dep.Spec.Template.Spec.Tolerations)
	}
}

func TestBuildDeployment_KAIShareScalesMemory(t *testing.T) {
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "kai", GPUFraction: "0.5", Count: 1}
	dep := BuildDeployment(pool, gpuImage, modelsync.Plan(pool, "artifact", "", modelRef, modelsync.Options{}), false)
	c := dep.Spec.Template.Spec.Containers[0]
	if got := argAfter(c.Args, "--mem-fraction-static"); got != "0.350" {
		t.Errorf("--mem-fraction-static = %q, want 0.350 (0.70 of a half GPU)", got)
	}
	if dep.Spec.Template.Annotations["gpu-fraction"] != "0.5" {
		t.Errorf("annotations %v", dep.Spec.Template.Annotations)
	}
	if _, ok := c.Resources.Limits[hardware.GPUResourceName]; ok {
		t.Errorf("limits %v", c.Resources.Limits)
	}
	// Where KAI caps the share's memory (HamiCore), SGLang sizes itself against what it sees.
	isolated := BuildDeployment(pool, gpuImage, modelsync.Plan(pool, "artifact", "", modelRef, modelsync.Options{}), true)
	if got := argAfter(isolated.Spec.Template.Spec.Containers[0].Args, "--mem-fraction-static"); got != memFractionGPU {
		t.Errorf("memory-isolated share: --mem-fraction-static = %q, want %s", got, memFractionGPU)
	}
}

func TestBuildDeployment_MountsSharedMemoryAndCache(t *testing.T) {
	dep := BuildDeployment(testPool(), cpuImage, modelsync.Plan(testPool(), "artifact", "", modelRef, modelsync.Options{}), false)
	var shm, cache *corev1.Volume
	for i := range dep.Spec.Template.Spec.Volumes {
		v := &dep.Spec.Template.Spec.Volumes[i]
		switch v.Name {
		case shmVolumeName:
			shm = v
		case modelsync.CacheVolumeName:
			cache = v
		}
	}
	if shm == nil || shm.EmptyDir == nil || shm.EmptyDir.Medium != corev1.StorageMediumMemory || shm.EmptyDir.SizeLimit.String() != shmSizeLimitValue {
		t.Fatalf("/dev/shm volume = %+v, want a %s memory-backed emptyDir", shm, shmSizeLimitValue)
	}
	if cache == nil || cache.EmptyDir == nil {
		t.Fatalf("HF cache volume missing: %+v", dep.Spec.Template.Spec.Volumes)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if len(c.Env) != 1 || c.Env[0].Name != "HF_HOME" || c.Env[0].Value != hfCacheMountPath {
		t.Errorf("HF_HOME env = %+v", c.Env)
	}
}

func TestBuildService_MatchesDeploymentSelector(t *testing.T) {
	pool := testPool()
	svc, dep := BuildService(pool), BuildDeployment(pool, cpuImage, modelsync.Plan(pool, "artifact", "", modelRef, modelsync.Options{}), false)
	if svc.Kind != "Service" || svc.APIVersion != "v1" {
		t.Fatalf("TypeMeta = %s/%s", svc.APIVersion, svc.Kind)
	}
	for k, v := range dep.Spec.Selector.MatchLabels {
		if svc.Spec.Selector[k] != v {
			t.Errorf("service selector %s=%s, deployment %s", k, svc.Spec.Selector[k], v)
		}
	}
	if svc.Spec.Ports[0].Port != ServingPort || svc.Spec.Ports[0].TargetPort.IntValue() != ServingPort {
		t.Errorf("service port = %+v, want %d", svc.Spec.Ports[0], ServingPort)
	}
}

func TestEndpoint(t *testing.T) {
	if got, want := Endpoint(testPool()), "http://qwen-pool-standalone.default.svc.cluster.local:30000/v1"; got != want {
		t.Fatalf("Endpoint() = %q, want %q", got, want)
	}
}
