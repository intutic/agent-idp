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

package inference

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// InferenceObjectiveGVK is llm-d's InferenceObjective (llm-d-router v1.0.0 serves v1 and stores
// v1alpha2): a request priority on one or more InferencePools, which the endpoint picker reads.
var InferenceObjectiveGVK = schema.GroupVersionKind{Group: "llm-d.ai", Version: "v1", Kind: "InferenceObjective"}

// ObjectiveHeader is the request header that names a request's InferenceObjective (llm-d-router
// v1.0.0, pkg/epp/metadata ObjectiveKey).
const ObjectiveHeader = "x-llm-d-inference-objective"

// LabelObjectivePool marks a pool's InferenceObjectives with the pool they belong to.
const LabelObjectivePool = "platform.agentidp.io/objective-pool"

// ObjectiveName is the InferenceObjective of pool's objective; it is also the header value its
// requests carry.
func ObjectiveName(pool, objective string) string { return pool + "-" + objective }

// BuildInferenceObjective renders one of a pool's objectives on its InferencePool.
func BuildInferenceObjective(namespace, pool, objective string, priority int32) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": ObjectiveName(pool, objective), "namespace": namespace,
			"labels": map[string]any{LabelObjectivePool: pool}},
		"spec": map[string]any{
			"priority": int64(priority),
			"poolRefs": []any{map[string]any{"group": Group, "kind": KindInferencePool, "name": InferencePoolName(pool)}},
		},
	}}
	u.SetGroupVersionKind(InferenceObjectiveGVK)
	return u
}
