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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kai"
	"k8s.io/utils/ptr"
)

var testOptions = Options{Image: "ray:test", RayVersion: "2.56.0", ModelStoreEndpoint: "http://minio.agentidp-system.svc.cluster.local:9000"}

const testModelSource = "s3://models/default/qwen-0.5b"

func testPool(name string) *platformv1beta1.ModelPool {
	return &platformv1beta1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: platformv1beta1.ModelPoolSpec{
			BaseModel:    "qwen-0.5b",
			ArtifactRef:  "qwen-0.5b-artifact",
			Quantization: "none",
			Autoscaling: platformv1beta1.ModelPoolAutoscaling{
				MinReplicas: 1, MaxReplicas: 3, TargetQueueDepth: 4,
			},
			ScaleToZero: ptr.To(true),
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

func TestBuildRayService_VolcanoQueueLabel(t *testing.T) {
	pool := testPool("qwen-pool")
	opts := testOptions
	opts.VolcanoQueue = "agentidp-serving"

	rs, err := BuildRayService(pool, testModelSource, "", opts)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	if got := rs.GetLabels()[volcanoQueueLabel]; got != "agentidp-serving" {
		t.Fatalf("%s label = %q, want %q", volcanoQueueLabel, got, "agentidp-serving")
	}
}

// On KAI the RayService carries KAI's queue label, which KubeRay copies onto every Ray pod, and
// not Volcano's: KubeRay runs one batch scheduler.
func TestBuildRayService_KAIQueueLabel(t *testing.T) {
	opts := testOptions
	opts.KAIQueue = "tenant-acme"
	opts.VolcanoQueue = "agentidp-serving"
	rs, err := BuildRayService(testPool("qwen-pool"), testModelSource, "", opts)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	labels := rs.GetLabels()
	if labels[kai.QueueLabel] != "tenant-acme" {
		t.Errorf("%s = %q", kai.QueueLabel, labels[kai.QueueLabel])
	}
	if _, found := labels[volcanoQueueLabel]; found {
		t.Errorf("labels %v: no Volcano queue on KAI", labels)
	}
	// On the pod templates too, so a changed queue changes the cluster spec and KubeRay rolls a cluster.
	head, _, _ := unstructured.NestedString(rs.Object, "spec", "rayClusterConfig", "headGroupSpec", "template", "metadata", "labels", kai.QueueLabel)
	groups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	worker, _, _ := unstructured.NestedString(groups[0].(map[string]any), "template", "metadata", "labels", kai.QueueLabel)
	if head != "tenant-acme" || worker != "tenant-acme" {
		t.Errorf("pod template queue labels: head %q worker %q", head, worker)
	}
	// Off KAI the templates are as before: no rollover of every Ray pool on upgrade.
	plain, _ := BuildRayService(testPool("qwen-pool"), testModelSource, "", testOptions)
	l, _, _ := unstructured.NestedStringMap(plain.Object, "spec", "rayClusterConfig", "headGroupSpec", "template", "metadata", "labels")
	if l[kai.QueueLabel] != "" {
		t.Errorf("head labels off KAI: %v", l)
	}
}

func TestBuildRayService_NoVolcanoQueueOmitsLabel(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	if _, found := rs.GetLabels()[volcanoQueueLabel]; found {
		t.Fatalf("labels = %v, want no %s key when VolcanoQueue is empty", rs.GetLabels(), volcanoQueueLabel)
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
	if wg["replicas"] != int64(1) || wg["minReplicas"] != int64(0) || wg["maxReplicas"] != int64(3) {
		t.Fatalf("worker group replica bounds = %v, want {replicas:1 minReplicas:0 maxReplicas:3}", wg)
	}
}

// Without Ray's autoscaler nothing adds a worker for a waiting replica, so the group keeps the
// pool's floor.
func TestBuildRayService_WorkerFloorWithoutAutoscaler(t *testing.T) {
	pool := testPool("fixed-pool")
	pool.Spec.ScaleToZero = ptr.To(false)
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	workerGroups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	if wg, _ := workerGroups[0].(map[string]any); wg["minReplicas"] != int64(1) {
		t.Fatalf("minReplicas = %v, want the pool's floor of 1", wg["minReplicas"])
	}
}

func TestBuildRayService_GPUAccelerator(t *testing.T) {
	pool := testPool("gpu-pool")
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 2}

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

func containerEnv(t *testing.T, container map[string]any) map[string]string {
	t.Helper()
	env := map[string]string{}
	envList, _ := container["env"].([]any)
	for _, e := range envList {
		entry, _ := e.(map[string]any)
		name, _ := entry["name"].(string)
		if v, ok := entry["value"].(string); ok {
			env[name] = v
			continue
		}
		env[name] = "<valueFrom>"
	}
	return env
}

func headContainer(t *testing.T, rs *unstructured.Unstructured) map[string]any {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "headGroupSpec", "template", "spec", "containers")
	c, _ := containers[0].(map[string]any)
	return c
}

func workerContainer(t *testing.T, rs *unstructured.Unstructured) map[string]any {
	t.Helper()
	workerGroups, _, _ := unstructured.NestedSlice(rs.Object, "spec", "rayClusterConfig", "workerGroupSpecs")
	wg, _ := workerGroups[0].(map[string]any)
	tmpl, _ := wg["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	c, _ := containers[0].(map[string]any)
	return c
}

func TestBuildRayService_LoraPrefixWiresMinIOEnv(t *testing.T) {
	pool := testPool("qwen-pool")
	pool.Namespace = "agentidp-system"
	pool.Spec.Adapters = []platformv1beta1.ModelPoolAdapter{
		{Name: "customer-a", ArtifactRef: "customer-a-lora"},
	}
	loraPrefix := "s3://models/loras/agentidp-system/qwen-pool/"

	rs, err := BuildRayService(pool, testModelSource, loraPrefix, testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	wantEndpoint := "http://minio.agentidp-system.svc.cluster.local:9000"
	for _, tc := range []struct {
		name      string
		container map[string]any
	}{
		{"head", headContainer(t, rs)},
		{"worker", workerContainer(t, rs)},
	} {
		env := containerEnv(t, tc.container)
		if env["AWS_ENDPOINT_URL"] != wantEndpoint {
			t.Errorf("%s AWS_ENDPOINT_URL = %q, want %q", tc.name, env["AWS_ENDPOINT_URL"], wantEndpoint)
		}
		if env["AWS_ACCESS_KEY_ID"] != "<valueFrom>" || env["AWS_SECRET_ACCESS_KEY"] != "<valueFrom>" {
			t.Errorf("%s AWS credentials not sourced from a secretKeyRef: %v", tc.name, env)
		}
	}
}

// With no endpoint the store is AWS S3 itself: no endpoint override, the configured region.
func TestBuildRayService_AWSStoreSetsNoEndpoint(t *testing.T) {
	opts := testOptions
	opts.ModelStoreEndpoint, opts.ModelStoreRegion = "", "eu-west-1"
	rs, err := BuildRayService(testPool("qwen-pool"), testModelSource, "s3://models/loras/ns/qwen-pool/", opts)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	env := containerEnv(t, headContainer(t, rs))
	if _, set := env["AWS_ENDPOINT_URL"]; set {
		t.Errorf("AWS S3 needs no endpoint override: %v", env)
	}
	if env["AWS_DEFAULT_REGION"] != "eu-west-1" {
		t.Errorf("AWS_DEFAULT_REGION = %q, want eu-west-1", env["AWS_DEFAULT_REGION"])
	}
}

// A pool whose model source is not in the store (a Hugging Face repo id Ray fetches itself)
// and that has no LoRA registry gets no store credentials at all.
func TestBuildRayService_NoStoreOmitsS3Env(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, "Qwen/Qwen2.5-0.5B-Instruct", "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}

	if _, found := headContainer(t, rs)["env"]; found {
		t.Fatal("head container has an env key with nothing in the store, want none")
	}
	if _, found := workerContainer(t, rs)["env"]; found {
		t.Fatal("worker container has an env key with nothing in the store, want none")
	}
}

// An onboarded artifact's s3:// model source needs the store's credentials even without
// adapters: Ray Serve LLM loads the weights from the store itself.
func TestBuildRayService_StoreModelSourceCarriesS3Env(t *testing.T) {
	pool := testPool("qwen-pool")
	rs, err := BuildRayService(pool, testModelSource, "", testOptions)
	if err != nil {
		t.Fatalf("BuildRayService: %v", err)
	}
	env := containerEnv(t, workerContainer(t, rs))
	if env["AWS_ENDPOINT_URL"] != testOptions.ModelStoreEndpoint || env["AWS_ACCESS_KEY_ID"] != "<valueFrom>" {
		t.Fatalf("worker env = %v", env)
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
