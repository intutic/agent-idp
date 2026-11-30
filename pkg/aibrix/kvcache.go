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
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// connectorConfig loads AIBrix's offloading connector from its package (aibrix-kvcache 0.8+),
	// as AIBrix integrates with stock vLLM since v0.8.0.
	connectorConfig = `{"kv_connector":"AIBrixOffloadingConnector","kv_role":"kv_both",` +
		`"kv_connector_module_path":"aibrix_kvcache.integration.vllm.kv_connector.aibrix_offloading_connector_type1"}`
	// sharedVolume and sharedMountPath are the shared cache's volume in the engine pod.
	sharedVolume    = "aibrix-kvcache"
	sharedMountPath = "/aibrix-kvcache"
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
	// Shared, when set, is the pool's shared cache volume.
	Shared *SharedKVCache
}

// SharedKVCache is a pool's shared cache: a claim every replica mounts (AIBrix's SHFS backend).
type SharedKVCache struct {
	ClaimName string
	// Ingestion is Hot, All or Evicted.
	Ingestion string
}

// OffloadKVCache wires a vLLM Deployment's engine container for AIBrix's KV cache: its image,
// the connector, the host-memory cache (added to the container's memory) and, with a shared
// cache, the claim it lives on.
func OffloadKVCache(dep *appsv1.Deployment, engine string, kv KVCache) {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		if c.Name != engine {
			continue
		}
		c.Image = kv.EngineImage
		c.Args = append(c.Args, "--kv-transfer-config", connectorConfig)
		env := []corev1.EnvVar{
			{Name: "LD_LIBRARY_PATH", Value: driverLibraries},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_ENABLED", Value: "1"},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_EVICTION_POLICY", Value: "S3FIFO"},
			{Name: "AIBRIX_KV_CACHE_OL_L1_CACHE_CAPACITY_GB", Value: strconv.Itoa(int(kv.HostMemoryGiB))},
		}
		if sh := kv.Shared; sh != nil {
			env = append(env,
				corev1.EnvVar{Name: "AIBRIX_KV_CACHE_OL_L2_CACHE_BACKEND", Value: "SHFS"},
				corev1.EnvVar{Name: "AIBRIX_KV_CACHE_OL_SHFS_ROOT", Value: sharedMountPath},
				corev1.EnvVar{Name: "AIBRIX_KV_CACHE_OL_L2_CACHE_INGESTION_TYPE", Value: strings.ToUpper(sh.Ingestion)})
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: sharedVolume, MountPath: sharedMountPath})
			dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: sharedVolume,
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: sh.ClaimName}}})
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

// BuildSharedKVCacheClaim is a pool's shared cache claim in namespace.
func BuildSharedKVCacheClaim(namespace, name string, size resource.Quantity, storageClass, accessMode string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.PersistentVolumeAccessMode(accessMode)},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
	if storageClass != "" {
		pvc.Spec.StorageClassName = &storageClass
	}
	return pvc
}
