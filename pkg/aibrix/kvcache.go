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

package aibrix

import (
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	// driverLibraries are the paths NVIDIA's CUDA images search for the driver the node mounts
	// (GKE mounts it under /usr/local/nvidia). AIBrix's KV cache images replace the variable with
	// /usr/local/cuda/lib64 alone and then cannot find libcuda on GKE (found 2026-11-30).
	driverLibraries = "/usr/local/nvidia/lib64:/usr/local/nvidia/lib:/usr/local/cuda/lib64"
)

// KVCache is how a pool's engines offload their KV cache.
type KVCache struct {
	// EngineImage replaces the engine's image: vLLM with AIBrix's connector.
	EngineImage string
	// HostMemoryGiB is each replica's cache in host memory.
	HostMemoryGiB int32
}

// OffloadKVCache wires a vLLM Deployment's engine container for AIBrix's KV cache: its image,
// the connector and the host-memory cache, added to the container's memory.
func OffloadKVCache(dep *appsv1.Deployment, engine string, kv KVCache) {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		if c.Name != engine {
			continue
		}
		c.Image = kv.EngineImage
		c.Args = append(c.Args, "--kv-transfer-config", `{"kv_connector":"AIBrixOffloadingConnectorV1Type3","kv_role":"kv_both"}`)
		env := []corev1.EnvVar{
			{Name: "VLLM_USE_V1", Value: "1"},
			{Name: "LD_LIBRARY_PATH", Value: driverLibraries},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_ENABLED", Value: "1"},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_EVICTION_POLICY", Value: "S3FIFO"},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_CAPACITY_GB", Value: strconv.Itoa(int(kv.HostMemoryGiB))},
		}
		c.Env = append(setEnv(c.Env, env), env...)
		host := resource.MustParse(strconv.Itoa(int(kv.HostMemoryGiB)) + "Gi")
		for _, list := range []*corev1.ResourceList{&c.Resources.Requests, &c.Resources.Limits} {
			if *list == nil {
				continue
			}
			if m, ok := (*list)[corev1.ResourceMemory]; ok {
				m.Add(host)
				(*list)[corev1.ResourceMemory] = m
			}
		}
	}
}

// setEnv is env without the variables in override, which replace them.
func setEnv(env, override []corev1.EnvVar) []corev1.EnvVar {
	out := env[:0:0]
	for _, e := range env {
		replaced := false
		for _, o := range override {
			replaced = replaced || o.Name == e.Name
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return out
}
