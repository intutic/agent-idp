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

package ray

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

var testOptions = Options{Image: "ray:test", RayVersion: "2.56.0"}

const testModelSource = "s3://models/default/qwen-0.5b"

func testPool(name string) *platformv1alpha1.ModelPool {
	return &platformv1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: platformv1alpha1.ModelPoolSpec{
			BaseModel:    "qwen-0.5b",
			ArtifactRef:  "qwen-0.5b-artifact",
			Quantization: "none",
			Autoscaling: platformv1alpha1.ModelPoolAutoscaling{
				MinReplicas: 1, MaxReplicas: 3, TargetQueueDepth: 4,
			},
			ScaleToZero: true,
		},
	}
}

func TestBuildRayService_Identity(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	if rs.GroupVersionKind() != RayServiceGVK {
		t.Fatalf("GVK = %v, want %v", rs.GroupVersionKind(), RayServiceGVK)
	}
	if rs.GetName() != "qwen-pool" || rs.GetNamespace() != "default" {
		t.Fatalf("identity = %s/%s, want default/qwen-pool", rs.GetNamespace(), rs.GetName())
	}
}

func TestBuildRayService_RayClusterConfigShape(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	rayVersion, _, _ := unstructured.NestedString(rs.Object, "spec", "rayClusterConfig", "rayVersion")
	if rayVersion != "2.56.0" {
		t.Fatalf("rayVersion = %q, want 2.56.0", rayVersion)
	}
	enableAutoscaling, _, _ := unstructured.NestedBool(rs.Object, "spec", "rayClusterConfig", "enableInTreeAutoscaling")
	if !enableAutoscaling {
		t.Fatal("enableInTreeAutoscaling = false, want true (pool.Spec.ScaleToZero=true)")
	}

	workerGroups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	if len(workerGroups) != 1 {
		t.Fatalf("workerGroupSpecs has %d entries, want 1", len(workerGroups))
	}
	wg, _ := workerGroups[0].(map[string]any)
	if wg["replicas"] != int64(1) || wg["minReplicas"] != int64(1) || wg["maxReplicas"] != int64(3) {
		t.Fatalf("worker group replica bounds = %v, want {replicas:1 minReplicas:1 maxReplicas:3}", wg)
	}
}

func TestBuildRayService_GPUAccelerator(t *testing.T) {
	pool := testPool("gpu-pool")
	pool.Spec.Hardware = &platformv1alpha1.HardwareSpec{Accelerator: "gpu-l4", Count: 2}

	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	workerGroups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	wg, _ := workerGroups[0].(map[string]any)
	tmpl, _ := wg["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	container, _ := containers[0].(map[string]any)
	resources, _ := container["resources"].(map[string]any)
	requests, _ := resources["requests"].(map[string]any)
	if requests[gpuResourceName] != "2" {
		t.Fatalf("nvidia.com/gpu request = %v, want \"2\"", requests[gpuResourceName])
	}
}

func TestBuildRayService_NoAcceleratorOmitsGPUResource(t *testing.T) {
	pool := testPool("cpu-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	workerGroups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	wg, _ := workerGroups[0].(map[string]any)
	tmpl, _ := wg["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	container, _ := containers[0].(map[string]any)
	resources, _ := container["resources"].(map[string]any)
	requests, _ := resources["requests"].(map[string]any)
	if _, found := requests[gpuResourceName]; found {
		t.Fatalf("requests = %v, want no nvidia.com/gpu key when hardware is unset", requests)
	}
}

func TestBuildRayService_ServeConfigV2EmbedsBaseModel(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	serveConfigV2, _, _ := unstructured.NestedString(rs.Object, "spec", "serveConfigV2")
	if !strings.Contains(serveConfigV2, "qwen-0.5b") {
		t.Fatalf("serveConfigV2 doesn't mention the base model:\n%s", serveConfigV2)
	}
	if !strings.Contains(serveConfigV2, "ray.serve.llm:build_openai_app") {
		t.Fatalf("serveConfigV2 doesn't reference Ray Serve LLM's app builder:\n%s", serveConfigV2)
	}
}
