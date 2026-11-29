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

package nim

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestImageOf(t *testing.T) {
	for _, tc := range []struct{ ref, uri, repo, tag string }{
		{"nvcr.io/nim/meta/llama:1.12.0", "oci://nvcr.io/nim/meta/llama@sha256:ab", "nvcr.io/nim/meta/llama", "1.12.0@sha256:ab"},
		{"localhost:5001/nim/x:dev", "oci://localhost:5001/nim/x@sha256:cd", "localhost:5001/nim/x", "dev@sha256:cd"},
	} {
		repo, tag, err := ImageOf(tc.ref, tc.uri)
		if err != nil || repo != tc.repo || tag != tc.tag {
			t.Errorf("%s: %s %s %v", tc.ref, repo, tag, err)
		}
	}
	for _, bad := range [][2]string{
		{"nvcr.io/nim/x", "oci://nvcr.io/nim/x@sha256:ab"},   // no tag
		{"nvcr.io/nim/x:1", "s3://models/x"},                 // not an onboarded image
		{"nvcr.io/nim/x:1", "oci://nvcr.io/nim/y@sha256:ab"}, // another image's digest
	} {
		if _, _, err := ImageOf(bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// A pool's NIMService: the verified image, the class's Secrets and cache, the pool's GPUs and
// placement, its pool label (its NetworkPolicy selects on it) and, on KAI, the scheduler and queue.
func TestBuildNIMService(t *testing.T) {
	pool := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "llama", Namespace: "team"},
		Spec: platformv1beta1.ModelPoolSpec{
			Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 2, MaxReplicas: 2},
			Hardware:    &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1},
		}}
	size := resource.MustParse("80Gi")
	class := &platformv1beta1.ServingClassNIM{AuthSecretName: "ngc-api", ImagePullSecretName: "ngc-pull", CacheSize: &size, StorageClassName: "standard-rwo",
		Env: []corev1.EnvVar{{Name: "NIM_MAX_MODEL_LEN", Value: "8192"}}}
	svc := BuildNIMService(pool, "nvcr.io/nim/meta/llama", "1.12.0@sha256:ab", class, Placement{SchedulerName: "kai-scheduler",
		Labels: map[string]string{"kai.scheduler/queue": "tenant-acme"}})
	get := func(path ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(svc.Object, append([]string{"spec"}, path...)...)
		return v
	}
	if svc.GroupVersionKind() != NIMServiceGVK || svc.GetName() != "llama" || svc.GetNamespace() != "team" {
		t.Fatalf("object %v %s/%s", svc.GroupVersionKind(), svc.GetNamespace(), svc.GetName())
	}
	for path, want := range map[string]any{
		"image.repository": "nvcr.io/nim/meta/llama", "image.tag": "1.12.0@sha256:ab", "authSecret": "ngc-api",
		"storage.pvc.size": "80Gi", "storage.pvc.storageClass": "standard-rwo", "storage.pvc.volumeAccessMode": "ReadWriteOnce", "replicas": int64(2),
		"expose.service.port": int64(ServingPort), "schedulerName": "kai-scheduler", "inferencePlatform": "standalone",
	} {
		if got := get(splitPath(path)...); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if env, _ := get("env").([]any); len(env) != 1 || env[0].(map[string]any)["value"] != "8192" {
		t.Errorf("env %v: the class's NIM settings", env)
	}
	if secrets, _ := get("image", "pullSecrets").([]any); len(secrets) != 1 || secrets[0] != "ngc-pull" {
		t.Errorf("pullSecrets %v", secrets)
	}
	if create, _ := get("storage", "pvc", "create").(bool); !create {
		t.Error("the operator makes the cache volume")
	}
	if gpus, _ := get("resources", "limits", "nvidia.com/gpu").(string); gpus != "1" {
		t.Errorf("GPU limit %v", get("resources"))
	}
	labels, _ := get("labels").(map[string]any)
	if labels[platformv1beta1.LabelModelPool] != "llama" || labels["kai.scheduler/queue"] != "tenant-acme" {
		t.Errorf("labels %v", labels)
	}
	if tol, _ := get("tolerations").([]any); len(tol) != 1 {
		t.Errorf("tolerations %v: the GPU-node toleration", tol)
	}
	if get("affinity", "nodeAffinity") == nil {
		t.Error("the GPU model's node affinity")
	}
	if get("scale") != nil {
		t.Error("a fixed count when max equals min")
	}

	pool.Spec.Autoscaling.MaxReplicas = 4
	scaled := BuildNIMService(pool, "r", "t", class, Placement{})
	if _, found, _ := unstructured.NestedFieldNoCopy(scaled.Object, "spec", "replicas"); found {
		t.Error("no replica count beside the NIM Operator's HPA")
	}
	hpa, _, _ := unstructured.NestedMap(scaled.Object, "spec", "scale", "hpa")
	if hpa["minReplicas"] != int64(2) || hpa["maxReplicas"] != int64(4) {
		t.Errorf("hpa %v", hpa)
	}
	if v, _, _ := unstructured.NestedFieldNoCopy(scaled.Object, "spec", "schedulerName"); v != nil {
		t.Error("no scheduler name off KAI")
	}
	if cpu, _, _ := unstructured.NestedString(scaled.Object, "spec", "resources", "requests", "cpu"); cpu != cpuRequest {
		t.Errorf("CPU request %q: the HPA's utilization needs one", cpu)
	}

	rwx := "filestore"
	pool.Spec.Storage = &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{
		Size: resource.MustParse("200Gi"), StorageClassName: &rwx, AccessMode: "ReadWriteMany"}}
	cached := BuildNIMService(pool, "r", "t", class, Placement{})
	pvc, _, _ := unstructured.NestedMap(cached.Object, "spec", "storage", "pvc")
	if pvc["size"] != "200Gi" || pvc["storageClass"] != "filestore" || pvc["volumeAccessMode"] != "ReadWriteMany" {
		t.Errorf("pvc %v: the pool's storage.cache wins over the class", pvc)
	}
}

func TestRefusalSharedCache(t *testing.T) {
	spec := platformv1beta1.ModelPoolSpec{Serving: platformv1beta1.ModelPoolServing{Mode: "Standalone"},
		Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1},
		Hardware:    &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}}
	if msg := Refusal(&spec); msg != "" {
		t.Fatalf("one replica on a GPU: %s", msg)
	}
	spec.Autoscaling.MaxReplicas = 3
	if msg := Refusal(&spec); !strings.Contains(msg, "ReadWriteMany") {
		t.Errorf("three replicas on the class's ReadWriteOnce cache: %q", msg)
	}
	spec.Storage = &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("1Gi"), AccessMode: "ReadWriteMany"}}
	if msg := Refusal(&spec); msg != "" {
		t.Errorf("a shared cache: %s", msg)
	}
	// A KAI share is the reconciler's to judge (it needs KAI's HamiCore mode), not the spec's.
	spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1, Fractional: "kai", GPUFraction: "0.5"}
	if msg := Refusal(&spec); msg != "" {
		t.Errorf("a NIM on a KAI share: %q", msg)
	}
}

// A NIM on a KAI share carries KAI's gpu-fraction annotation and requests no whole GPU, which KAI
// refuses beside a fraction.
func TestBuildNIMServiceKAIShare(t *testing.T) {
	pool := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "team"},
		Spec: platformv1beta1.ModelPoolSpec{Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1},
			Hardware: &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1, Fractional: "kai", GPUFraction: "0.75"}}}
	svc := BuildNIMService(pool, "nvcr.io/nim/meta/llama-3.1-8b-instruct", "1.15.5@sha256:abc",
		&platformv1beta1.ServingClassNIM{AuthSecretName: "a", ImagePullSecretName: "p"}, Placement{SchedulerName: "kai-scheduler"})
	if v, _, _ := unstructured.NestedString(svc.Object, "spec", "annotations", "gpu-fraction"); v != "0.75" {
		t.Errorf("gpu-fraction %q", v)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(svc.Object, "spec", "resources", "limits", "nvidia.com/gpu"); found {
		t.Error("a KAI share requests no whole GPU")
	}
}

func splitPath(p string) []string {
	var out []string
	start := 0
	for i := range len(p) {
		if p[i] == '.' {
			out = append(out, p[start:i])
			start = i + 1
		}
	}
	return append(out, p[start:])
}

func TestReadStatus(t *testing.T) {
	svc := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"state": "Ready", "model": map[string]any{"name": "meta/llama-3.2-1b-instruct"},
		"conditions": []any{map[string]any{"type": "Ready", "status": "True", "message": ""}},
	}}}
	if s := ReadStatus(svc); !s.Ready || s.Model != "meta/llama-3.2-1b-instruct" {
		t.Errorf("ready: %+v", s)
	}
	svc.Object["status"] = map[string]any{"state": "NotReady", "conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "reason": "NotReady", "message": "deployment llama is not ready"}}}
	if s := ReadStatus(svc); s.Ready || s.Message != "deployment llama is not ready" {
		t.Errorf("not ready: %+v", s)
	}
	svc.Object["status"] = map[string]any{"state": "Failed", "conditions": []any{
		map[string]any{"type": "Failed", "status": "True", "reason": "DeploymentFailed", "message": "image pull"}}}
	if s := ReadStatus(svc); s.Ready || !s.Failed || s.Message != "image pull" {
		t.Errorf("failed: %+v", s)
	}
}
