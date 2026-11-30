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
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func engineDeployment() *appsv1.Deployment {
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: "vllm", Image: "vllm/vllm-openai:v0.10.2", Args: []string{"--port", "8000"},
		Env: []corev1.EnvVar{{Name: "LD_LIBRARY_PATH", Value: "/old"}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("10Gi")},
		},
	}}
	return dep
}

func env(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		if _, dup := out[e.Name]; dup {
			out[e.Name] = "DUPLICATE"
			continue
		}
		out[e.Name] = e.Value
	}
	return out
}

func TestOffloadKVCacheHostMemory(t *testing.T) {
	dep := engineDeployment()
	OffloadKVCache(dep, "vllm", KVCache{EngineImage: "aibrix/vllm-openai:kv", HostMemoryGiB: 4})
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Image != "aibrix/vllm-openai:kv" {
		t.Errorf("image = %s", c.Image)
	}
	if i := slices.Index(c.Args, "--kv-transfer-config"); i < 0 || c.Args[i+1] != `{"kv_connector":"AIBrixOffloadingConnectorV1Type3","kv_role":"kv_both"}` {
		t.Errorf("args = %v, want the AIBrix connector", c.Args)
	}
	e := env(c)
	if e["AIBRIX_KV_CACHE_OL_L1_CACHE_CAPACITY_GB"] != "4" || e["VLLM_USE_V1"] != "1" {
		t.Errorf("env = %v", e)
	}
	if e["LD_LIBRARY_PATH"] != driverLibraries {
		t.Errorf("LD_LIBRARY_PATH = %q, want the driver paths, set once", e["LD_LIBRARY_PATH"])
	}
	if got := c.Resources.Requests[corev1.ResourceMemory]; got.Cmp(resource.MustParse("12Gi")) != 0 {
		t.Errorf("memory request = %s, want 8Gi + 4Gi", got.String())
	}
	if got := c.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("14Gi")) != 0 {
		t.Errorf("memory limit = %s, want 10Gi + 4Gi", got.String())
	}
}
