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

package substrate

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func sourcePool(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ate.dev/v1alpha1", "kind": "WorkerPool",
		"metadata": map[string]any{"name": "kagent-default", "namespace": "kagent"},
		"spec": map[string]any{"replicas": int64(2), "sandboxClass": "gvisor",
			"workerImage": "ghcr.io/kagent-dev/substrate/ateom-gvisor:v0.2.0-beta5"},
		"status": map[string]any{"readyReplicas": int64(2), "replicas": int64(2), "selector": "ate.dev/worker-pool=kagent-default"},
	}}
}

func TestBuildWorkerPool_CopiesTheKagentPoolShape(t *testing.T) {
	u, err := BuildWorkerPool("team-a", "kagent-default", sourcePool(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	if u.GetNamespace() != "team-a" || u.GetName() != "kagent-default" || u.GetKind() != "WorkerPool" {
		t.Errorf("identity = %s/%s %s", u.GetNamespace(), u.GetName(), u.GetKind())
	}
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	image, _, _ := unstructured.NestedString(u.Object, "spec", "workerImage")
	class, _, _ := unstructured.NestedString(u.Object, "spec", "sandboxClass")
	if replicas != 1 || class != "gvisor" || !strings.HasPrefix(image, "ghcr.io/kagent-dev/substrate/ateom-gvisor") {
		t.Errorf("spec = %v", u.Object["spec"])
	}
	if _, has := u.Object["status"]; has {
		t.Error("the rendered pool must not carry the source's status")
	}
	src := sourcePool(t)
	unstructured.RemoveNestedField(src.Object, "spec", "workerImage")
	if _, err := BuildWorkerPool("team-a", "kagent-default", src, 1); err == nil {
		t.Error("a source without workerImage must be refused")
	}
}

func TestWorkerPoolReadyAndSelector(t *testing.T) {
	pool := sourcePool(t)
	if ok, msg := WorkerPoolReady(pool); !ok || msg != "2/2 workers ready" {
		t.Errorf("ready = %v %q", ok, msg)
	}
	if sel := WorkerPoolSelector(pool); sel["ate.dev/worker-pool"] != "kagent-default" || len(sel) != 1 {
		t.Errorf("selector = %v", sel)
	}
	unstructured.RemoveNestedField(pool.Object, "status")
	if ok, _ := WorkerPoolReady(pool); ok {
		t.Error("no status must read as not ready")
	}
	if sel := WorkerPoolSelector(pool); sel[WorkerPoolLabel] != "kagent-default" {
		t.Errorf("fallback selector = %v", sel)
	}
}

func TestCredentialPolicy_RoundTrip(t *testing.T) {
	raw := `policies: [{"allowedNamespaces":["kagent"],"atespace":"kagent"},{"allowedNamespaces":["default"],"atespace":"default"}]` + "\n"
	p, err := ParseCredentialPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Policies) != 2 {
		t.Fatalf("policies = %+v", p.Policies)
	}
	if !p.Ensure("team-a") || p.Ensure("team-a") {
		t.Error("Ensure must add once and be idempotent")
	}
	if p.Ensure("kagent") {
		t.Error("an existing complete entry must not report a change")
	}
	out := p.Marshal()
	want := `policies: [{"atespace":"default","allowedNamespaces":["default"]},` +
		`{"atespace":"kagent","allowedNamespaces":["kagent"]},{"atespace":"team-a","allowedNamespaces":["team-a"]}]` + "\n"
	if out != want {
		t.Errorf("Marshal =\n%s\nwant\n%s", out, want)
	}
	again, err := ParseCredentialPolicy(out)
	if err != nil || len(again.Policies) != 3 {
		t.Fatalf("re-parse: %v %+v", err, again)
	}
	if !p.Remove("team-a") || p.Remove("team-a") {
		t.Error("Remove must drop once and be idempotent")
	}
	if Hash(out) == Hash(p.Marshal()) {
		t.Error("different content must hash differently")
	}
	empty, err := ParseCredentialPolicy("")
	if err != nil || empty.Marshal() != "policies: []\n" {
		t.Errorf("empty policy: %v %q", err, empty.Marshal())
	}
}
