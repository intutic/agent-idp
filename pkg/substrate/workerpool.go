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

// Package substrate renders the Agent Substrate objects this operator owns on the kagent 1.0
// path. kagent resolves a Harness's substrate.workerPoolRef in the AgentTemplate's OWN namespace
// (found live 2026-09-23: `WorkerPool "e2e-m4b/kagent-default" not found` while kagent's pool sat
// in kagent/), so every namespace that hosts kagent-1.0 agents needs its own gVisor WorkerPool and
// its own entry in Substrate's credential-provider namespace policy. The Workspace reconciler
// (internal/controller/workspace_controller.go) creates both from the helpers here; they are
// unstructured, SSA-applied, and touch only the fields Substrate's own controller does not manage.
package substrate

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// WorkerPoolGVK is Agent Substrate's WorkerPool (test/crds/external/substrate-workerpools.yaml).
var WorkerPoolGVK = schema.GroupVersionKind{Group: "ate.dev", Version: "v1alpha1", Kind: "WorkerPool"}

// WorkerPoolLabel is the label Substrate's controller puts on a pool's worker pods (verified live
// 2026-09-24: `ate.dev/worker-pool=<pool>`, and `status.selector` names the same key), which is
// what a per-namespace NetworkPolicy selects on. Keys under ate.dev/ are reserved to Substrate, so
// the operator sets no label of its own on the pool template.
const WorkerPoolLabel = "ate.dev/worker-pool"

// BuildWorkerPool renders the WorkerPool named name in namespace with replicas gVisor workers,
// taking sandboxClass and workerImage from source — kagent's own pool in the kagent namespace,
// so every tenant pool runs exactly the worker build kagent was installed with.
func BuildWorkerPool(namespace, name string, source *unstructured.Unstructured, replicas int64) (*unstructured.Unstructured, error) {
	sandboxClass, _, _ := unstructured.NestedString(source.Object, "spec", "sandboxClass")
	workerImage, _, _ := unstructured.NestedString(source.Object, "spec", "workerImage")
	if workerImage == "" {
		return nil, fmt.Errorf("source WorkerPool %s/%s has no spec.workerImage", source.GetNamespace(), source.GetName())
	}
	if sandboxClass == "" {
		sandboxClass = "gvisor"
	}
	if replicas < 1 {
		replicas = 1
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": WorkerPoolGVK.GroupVersion().String(),
		"kind":       WorkerPoolGVK.Kind,
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec": map[string]any{
			"replicas":     replicas,
			"sandboxClass": sandboxClass,
			"workerImage":  workerImage,
		},
	}}, nil
}

// WorkerPoolReady reports whether pool has at least one ready worker, with a short message
// suitable for a condition when it has not.
func WorkerPoolReady(pool *unstructured.Unstructured) (bool, string) {
	ready, _, _ := unstructured.NestedInt64(pool.Object, "status", "readyReplicas")
	want, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
	if ready >= 1 {
		return true, fmt.Sprintf("%d/%d workers ready", ready, want)
	}
	return false, fmt.Sprintf("0/%d workers ready", want)
}

// WorkerPoolSelector returns the label selector Substrate reports for pool's worker pods
// (status.selector, a single key=value), falling back to WorkerPoolLabel before the status is
// written.
func WorkerPoolSelector(pool *unstructured.Unstructured) map[string]string {
	if sel, _, _ := unstructured.NestedString(pool.Object, "status", "selector"); sel != "" {
		if key, value, ok := strings.Cut(sel, "="); ok && !strings.ContainsAny(value, ",!") {
			return map[string]string{key: value}
		}
	}
	return map[string]string{WorkerPoolLabel: pool.GetName()}
}
