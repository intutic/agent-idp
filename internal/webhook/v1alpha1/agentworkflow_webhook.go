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

package v1alpha1

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// nolint:unused
var agentworkflowlog = logf.Log.WithName("agentworkflow-resource")

// SetupAgentWorkflowWebhookWithManager registers the webhook for AgentWorkflow in the
// manager.
func SetupAgentWorkflowWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1alpha1.AgentWorkflow{}).
		WithValidator(&AgentWorkflowCustomValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1alpha1-agentworkflow,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=agentworkflows,verbs=create;update,versions=v1alpha1,name=vagentworkflow-v1alpha1.kb.io,admissionReviewVersions=v1

// AgentWorkflowCustomValidator enforces the one structural rule the CRD schema's own CEL
// rule cannot express: spec.steps' dependency graph must be acyclic. CEL (see
// api/v1alpha1/agentworkflow_types.go's XValidation) already catches a DANGLING dependency
// (a name not present in steps at all) — that's a simple per-element existence check CEL
// handles natively. A genuine CYCLE (two or more steps whose dependencies loop back on each
// other) requires an actual topological sort, which CEL has no primitive for — this
// validator runs Kahn's algorithm instead, needing no client/cross-object lookups at all
// (unlike every other custom validator in this package), so it stays a pure, cheap
// structural check.
type AgentWorkflowCustomValidator struct{}

func (v *AgentWorkflowCustomValidator) ValidateCreate(_ context.Context, obj *platformv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	agentworkflowlog.Info("Validation for AgentWorkflow upon creation", "name", obj.GetName())
	return nil, validateAcyclic(obj)
}

func (v *AgentWorkflowCustomValidator) ValidateUpdate(_ context.Context, _, newObj *platformv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	agentworkflowlog.Info("Validation for AgentWorkflow upon update", "name", newObj.GetName())
	return nil, validateAcyclic(newObj)
}

func (v *AgentWorkflowCustomValidator) ValidateDelete(_ context.Context, _ *platformv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	return nil, nil
}

// validateAcyclic runs Kahn's algorithm over aw.Spec.Steps' dependency graph: repeatedly
// remove every step whose remaining in-degree (count of not-yet-removed dependencies) is
// zero; if any steps are left once no more can be removed, the remainder forms at least one
// cycle. A dangling dependency (naming a step that doesn't exist in this spec at all) is
// harmless to this algorithm — it just never contributes an in-degree-zero node of its own
// and is never popped — since the CRD schema's own CEL rule already rejects that case
// before this webhook ever sees the object.
func validateAcyclic(aw *platformv1alpha1.AgentWorkflow) error {
	inDegree := make(map[string]int, len(aw.Spec.Steps))
	dependents := make(map[string][]string, len(aw.Spec.Steps))
	for _, s := range aw.Spec.Steps {
		if _, ok := inDegree[s.Name]; !ok {
			inDegree[s.Name] = 0
		}
	}
	for _, s := range aw.Spec.Steps {
		for _, dep := range s.Dependencies {
			// A dangling dependency (naming a step absent from this spec entirely) is
			// skipped here, not counted against s's in-degree — found live in this
			// webhook's own unit test: counting it anyway leaves s's in-degree stuck
			// above zero forever (the phantom name is never itself a node this algorithm
			// pops), misreporting a plain dangling reference as a cycle. The CRD schema's
			// own CEL rule is the sole rejector of dangling references; this algorithm
			// only ever needs to reason about edges between steps that genuinely exist.
			if _, ok := inDegree[dep]; !ok {
				continue
			}
			inDegree[s.Name]++
			dependents[dep] = append(dependents[dep], s.Name)
		}
	}

	queue := make([]string, 0, len(inDegree))
	for name, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, name)
		}
	}

	visited := 0
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		visited++
		for _, dependent := range dependents[name] {
			inDegree[dependent]--
			if inDegree[dependent] == 0 {
				queue = append(queue, dependent)
			}
		}
	}

	if visited != len(aw.Spec.Steps) {
		return denyf("spec.steps contains a dependency cycle")
	}
	return nil
}
