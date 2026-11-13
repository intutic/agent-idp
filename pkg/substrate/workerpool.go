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
var WorkerPoolGVK = schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "WorkerPool"}

// SandboxConfigGVK is Agent Substrate's cluster-scoped SandboxConfig (test/crds/external/substrate-sandboxconfigs.yaml):
// the sandbox binaries a pool's class runs.
var SandboxConfigGVK = schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "SandboxConfig"}

// SandboxConfigDefaultAnnotation marks the SandboxConfig a pool of its class uses when it names none.
const SandboxConfigDefaultAnnotation = "sandboxconfig.ate.dev/is-class-default"

// KVMResource is the device Substrate requests for microvm workers; a node offering it can run them.
const KVMResource = "ate.dev/kvm"

// SandboxConfigDefaultClass is the class a SandboxConfig that names none is for (the CRD default).
const SandboxConfigDefaultClass = "gvisor"

// WorkerPoolLabel is the label Substrate's controller puts on a pool's worker pods (verified live
// 2026-09-24: `ate.dev/worker-pool=<pool>`, and `status.selector` names the same key), which is
// what a per-namespace NetworkPolicy selects on. Keys under ate.dev/ are reserved to Substrate, so
// the operator sets no label of its own on the pool template.
const WorkerPoolLabel = "ate.dev/worker-pool"

// WorkerServiceAccount is the ServiceAccount Substrate runs a namespace's pool workers under.
const WorkerServiceAccount = "ateworker"

// kagent 1.0 (from alpha5) pins each ActorTemplate to its pool by a worker selector on these two
// labels, and Substrate registers a pool's workers with the pool's own labels. A pool without them
// gets workers that never take an actor: ate-api reports "no worker has room for the actor" and
// the Agent stays ActorTemplatePending (found live 2026-10-21; kagent's own pool carries them from
// its chart; keys from kagent's go/core/internal/substrate/actor_template.go).
const (
	KagentWorkerPoolNameLabel      = "kagent.dev/worker-pool-name"
	KagentWorkerPoolNamespaceLabel = "kagent.dev/worker-pool-namespace"
)

// BuildWorkerPool renders the WorkerPool named name in namespace with replicas gVisor workers,
// taking spec.sandboxClasses and spec.workerImage from source (kagent's own pool in the kagent
// namespace), so every tenant pool runs exactly the worker build and sandbox config kagent was
// installed with. A class's configRef names a cluster-scoped SandboxConfig, so it is valid in any
// namespace. The pool carries kagent's two worker-pool labels. The worker ServiceAccount is left
// to Substrate, which creates WorkerServiceAccount in the pool's namespace.
func BuildWorkerPool(namespace, name string, source *unstructured.Unstructured, replicas int64) (*unstructured.Unstructured, error) {
	classes, _, _ := unstructured.NestedSlice(source.Object, "spec", "sandboxClasses")
	workerImage, _, _ := unstructured.NestedString(source.Object, "spec", "workerImage")
	if workerImage == "" {
		return nil, fmt.Errorf("source WorkerPool %s/%s has no spec.workerImage", source.GetNamespace(), source.GetName())
	}
	if len(classes) == 0 {
		classes = []any{map[string]any{"name": "gvisor"}}
	}
	if replicas < 1 {
		replicas = 1
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": WorkerPoolGVK.GroupVersion().String(),
		"kind":       WorkerPoolGVK.Kind,
		"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{
			KagentWorkerPoolNameLabel:      name,
			KagentWorkerPoolNamespaceLabel: namespace,
		}},
		"spec": map[string]any{
			"replicas":       replicas,
			"sandboxClasses": classes,
			"workerImage":    workerImage,
		},
	}}, nil
}

// SandboxClassLabel marks a pool the operator created for one platform SandboxClass, naming it,
// so the Workspace reconciler can find and prune the pools no agent uses any more.
const SandboxClassLabel = "platform.agentidp.io/sandbox-class"

// PoolClass is the Substrate sandbox class a class pool runs (a platform SandboxClass's
// spec.substrate).
type PoolClass struct {
	// Name is the platform SandboxClass the pool is for.
	Name string
	// SandboxClass is Substrate's runtime family (gvisor, microvm).
	SandboxClass string
	// Config names a SandboxConfig; empty is the class default.
	Config string
	// WorkerImage is the worker build; empty takes source's, which must run the same class.
	WorkerImage string
}

// ClassPoolName is the WorkerPool an agent of the platform SandboxClass class runs in, beside base,
// the namespace's default pool.
func ClassPoolName(base, class string) string {
	return base + "-" + class
}

// SourceClass returns the Substrate class source (kagent's pool) runs and the SandboxConfig it names
// ("" for the class default).
func SourceClass(source *unstructured.Unstructured) (class, config string) {
	if classes, _, _ := unstructured.NestedSlice(source.Object, "spec", "sandboxClasses"); len(classes) > 0 {
		if c, ok := classes[0].(map[string]any); ok {
			class, _ = c["name"].(string)
			config, _, _ = unstructured.NestedString(c, "configRef", "name")
		}
	}
	if class == "" {
		class = SandboxConfigDefaultClass
	}
	return class, config
}

// BuildClassWorkerPool renders the pool name in namespace for class, with replicas workers. It
// carries kagent's two worker-pool labels, like the default pool, and SandboxClassLabel. A class
// of the same Substrate class as source (kagent's pool) that names no worker image or
// SandboxConfig takes source's, so it runs what kagent was installed with.
func BuildClassWorkerPool(namespace, name string, class PoolClass, source *unstructured.Unstructured, replicas int64) (*unstructured.Unstructured, error) {
	if len(name) > 63 {
		return nil, fmt.Errorf("WorkerPool name %q is %d characters; kagent selects a pool's workers by its name, a label value of at most 63", name, len(name))
	}
	sourceClass, sourceConfig := SourceClass(source)
	if class.Config == "" && sourceClass == class.SandboxClass {
		class.Config = sourceConfig
	}
	image := class.WorkerImage
	if image == "" {
		if sourceClass != class.SandboxClass {
			return nil, fmt.Errorf("SandboxClass %s runs Substrate class %s and sets no workerImage, but kagent's pool runs %s: set spec.substrate.workerImage",
				class.Name, class.SandboxClass, sourceClass)
		}
		image, _, _ = unstructured.NestedString(source.Object, "spec", "workerImage")
		if image == "" {
			return nil, fmt.Errorf("source WorkerPool %s/%s has no spec.workerImage", source.GetNamespace(), source.GetName())
		}
	}
	entry := map[string]any{"name": class.SandboxClass}
	if class.Config != "" {
		entry["configRef"] = map[string]any{"name": class.Config}
	}
	if replicas < 1 {
		replicas = 1
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": WorkerPoolGVK.GroupVersion().String(),
		"kind":       WorkerPoolGVK.Kind,
		"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{
			KagentWorkerPoolNameLabel:      name,
			KagentWorkerPoolNamespaceLabel: namespace,
			SandboxClassLabel:              class.Name,
		}},
		"spec": map[string]any{
			"replicas":       replicas,
			"sandboxClasses": []any{entry},
			"workerImage":    image,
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
