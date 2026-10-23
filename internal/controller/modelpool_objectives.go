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

package controller

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/inference"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// +kubebuilder:rbac:groups=llm-d.ai,resources=inferenceobjectives,verbs=get;list;watch;create;update;patch;delete

// reconcileObjectives applies an InferenceObjective on pool's InferencePool for each of its
// routing.objectives and deletes the ones it no longer declares. Without llm-d's CRD installed a
// pool that declares none is left alone, and one that declares some fails and says why.
func (r *ModelPoolReconciler) reconcileObjectives(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	want := map[string]bool{}
	for _, o := range pool.Spec.Routing.Objectives {
		obj := inference.BuildInferenceObjective(pool.Namespace, pool.Name, o.Name, o.Priority)
		if err := r.Applier.Apply(ctx, obj, pool); err != nil {
			if meta.IsNoMatchError(err) {
				return fmt.Errorf("routing.objectives needs llm-d's InferenceObjective CRD (llm-d-router), which this cluster does not serve: %w", err)
			}
			return fmt.Errorf("applying InferenceObjective %s: %w", obj.GetName(), err)
		}
		want[obj.GetName()] = true
	}
	return r.deleteObjectives(ctx, pool, want)
}

// deleteObjectives deletes pool's InferenceObjectives other than keep.
func (r *ModelPoolReconciler) deleteObjectives(ctx context.Context, pool *platformv1beta1.ModelPool, keep map[string]bool) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(inference.InferenceObjectiveGVK.GroupVersion().WithKind("InferenceObjectiveList"))
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace), client.MatchingLabels{inference.LabelObjectivePool: pool.Name}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("listing the pool's InferenceObjectives: %w", err)
	}
	for i := range list.Items {
		if keep[list.Items[i].GetName()] {
			continue
		}
		if err := r.Delete(ctx, &list.Items[i]); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("removing InferenceObjective %s: %w", list.Items[i].GetName(), err)
		}
	}
	return nil
}

// registerObjectives registers each of pool's objectives in the model router as a model of its
// own, the pool's upstream with every request naming the objective, deregisters the ones it no
// longer declares, and records the registered ones in status.objectives.
func (r *ModelPoolReconciler) registerObjectives(ctx context.Context, pool *platformv1beta1.ModelPool, base litellm.ModelSpec) error {
	var registered []string
	for _, o := range pool.Spec.Routing.Objectives {
		spec := base
		spec.Name = litellm.PoolObjectiveModelName(pool.Namespace, pool.Name, o.Name)
		spec.ID = spec.Name
		spec.ExtraHeaders = map[string]string{inference.ObjectiveHeader: inference.ObjectiveName(pool.Name, o.Name)}
		if err := r.LiteLLM.EnsureModel(ctx, spec); err != nil {
			return fmt.Errorf("registering objective %q in the model router: %w", o.Name, err)
		}
		registered = append(registered, o.Name)
	}
	for _, name := range pool.Status.Objectives {
		if slices.Contains(registered, name) {
			continue
		}
		if err := r.LiteLLM.DeleteModel(ctx, litellm.PoolObjectiveModelName(pool.Namespace, pool.Name, name)); err != nil {
			return fmt.Errorf("deregistering objective %q from the model router: %w", name, err)
		}
	}
	pool.Status.Objectives = registered
	return nil
}
