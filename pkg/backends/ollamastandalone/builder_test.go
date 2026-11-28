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

package ollamastandalone

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
)

func testPool() *platformv1beta1.ModelPool {
	return &platformv1beta1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: "team-a"},
		Spec: platformv1beta1.ModelPoolSpec{
			BaseModel:   "qwen-0.5b",
			ArtifactRef: "qwen-artifact",
			Serving:     platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineOllama},
		},
	}
}

func TestModelRef(t *testing.T) {
	cases := map[string]struct{ typ, ref, want string }{
		"ollama library name passes through": {"huggingface", "qwen2.5:0.5b", "qwen2.5:0.5b"},
		"hf repo becomes hf.co form":         {"huggingface", "Qwen/Qwen2.5-0.5B-Instruct-GGUF", "hf.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF"},
		"hf repo with quant tag":             {"huggingface", "Qwen/Qwen2.5-0.5B-Instruct-GGUF:Q4_K_M", "hf.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF:Q4_K_M"},
		"already hf.co":                      {"huggingface", "hf.co/Qwen/x", "hf.co/Qwen/x"},
		"other source types untouched":       {"oci", "registry.example/org/model:tag", "registry.example/org/model:tag"},
	}
	for name, c := range cases {
		if got := ModelRef(c.typ, c.ref); got != c.want {
			t.Errorf("%s: ModelRef(%q, %q) = %q, want %q", name, c.typ, c.ref, got, c.want)
		}
	}
}

func TestBuildDeploymentPullsAndServesUnderBaseModel(t *testing.T) {
	pool := testPool()
	dep := BuildDeployment(pool, "ollama/ollama:0.40.2", modelsync.Plan(pool, "artifact", "", "qwen2.5:0.5b", modelsync.Options{}))
	if dep.Name != "qwen-standalone" || dep.Kind != "Deployment" || dep.APIVersion != "apps/v1" {
		t.Fatalf("deployment identity = %s %s %s", dep.Name, dep.Kind, dep.APIVersion)
	}
	if *dep.Spec.Replicas != 1 {
		t.Fatalf("replicas = %d, want 1 for a pool with no minReplicas", *dep.Spec.Replicas)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Image != "ollama/ollama:0.40.2" || c.Name != ContainerName {
		t.Fatalf("container = %s %s", c.Name, c.Image)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["OLLAMA_PULL_MODEL"] != "qwen2.5:0.5b" || env["OLLAMA_SERVED_MODEL"] != "qwen-0.5b" || env["OLLAMA_MODELS"] != "/models/ollama" {
		t.Fatalf("env = %v", env)
	}
	if !strings.Contains(c.Command[2], "ollama pull") || !strings.Contains(c.Command[2], "ollama cp") {
		t.Fatalf("start script must pull then copy under the served name: %q", c.Command[2])
	}
	if c.ReadinessProbe == nil || c.ReadinessProbe.Exec == nil || strings.Join(c.ReadinessProbe.Exec.Command, " ") != "ollama show qwen-0.5b" {
		t.Fatalf("readiness must gate on the served model existing: %+v", c.ReadinessProbe)
	}
	if got := Endpoint(pool); got != "http://qwen-standalone.team-a.svc.cluster.local:11434/v1" {
		t.Fatalf("Endpoint = %q", got)
	}
	svc := BuildService(pool)
	if svc.Spec.Ports[0].Port != ServingPort || svc.Spec.Selector["app"] != "qwen-standalone" {
		t.Fatalf("service = %+v", svc.Spec)
	}
}

func TestBuildDeploymentKAIShare(t *testing.T) {
	pool := testPool()
	pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "kai", GPUFraction: "0.25", Count: 1}
	dep := BuildDeployment(pool, "ollama/ollama:0.40.2", modelsync.Plan(pool, "artifact", "", "qwen2.5:0.5b", modelsync.Options{}))
	if dep.Spec.Template.Annotations["gpu-fraction"] != "0.25" {
		t.Errorf("annotations %v", dep.Spec.Template.Annotations)
	}
	if len(dep.Spec.Template.Spec.Containers[0].Resources.Limits) != 0 {
		if _, ok := dep.Spec.Template.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]; ok {
			t.Errorf("a KAI share requests no whole GPU")
		}
	}
}

func TestBuildDeploymentImportsASyncedGGUF(t *testing.T) {
	pool := testPool()
	load := modelsync.Plan(pool, "qwen-gguf", "s3://models/team-a/qwen-gguf", "unused", modelsync.Options{ClientImage: "rclone:x", Endpoint: "http://minio:9000"})
	dep := BuildDeployment(pool, "ollama/ollama:0.40.2", load)
	spec := dep.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != modelsync.InitContainerName {
		t.Fatalf("a store artifact must be synced first: %+v", spec.InitContainers)
	}
	env := map[string]string{}
	for _, e := range spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["OLLAMA_MODEL_DIR"] != "/models/qwen-gguf" {
		t.Fatalf("the engine must import from the synced directory: %v", env)
	}
	if _, pulls := env["OLLAMA_PULL_MODEL"]; pulls {
		t.Fatalf("a synced model is not pulled: %v", env)
	}
}
