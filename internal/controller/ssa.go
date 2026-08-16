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

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Applier issues server-side-apply patches for every child object the operator creates,
// under one field manager identity (platformv1alpha1.FieldManager). It exists to enforce
// two rules from the implementation plan's SSA-discipline decision:
//
//  1. Third-party CRDs (kagent Agent/ModelConfig, RayService, Sandbox, Workflow, ...) MUST
//     be built as *unstructured.Unstructured populated with only the fields we actually
//     manage — never as typed Go structs from an upstream API package. A typed struct's
//     zero-valued optional fields serialize into the apply patch, which claims ownership of
//     fields we don't manage and then fights the upstream controller's own defaulting
//     forever (SSA "flapping"). Builder functions in pkg/kagent, pkg/ray, pkg/sandbox, and
//     pkg/pipelinerunner are responsible for emitting minimal unstructured objects; this
//     type does not enforce that at compile time, only in the accompanying documentation
//     and the conformance test suite's double-reconcile idempotency check.
//  2. ForceOwnership is safe for objects we exclusively own (everything carrying our
//     controller ownerRef) but must never be used against fields another controller
//     actively manages (KubeRay's own status subtree, HPA/KEDA-managed replica counts).
//     Apply always forces — callers who need shared ownership of a field must patch that
//     field through a different path, not through this helper.
type Applier struct {
	client.Client
	Scheme *runtime.Scheme
}

// NewApplier wraps c for SSA-based apply against scheme.
func NewApplier(c client.Client, scheme *runtime.Scheme) *Applier {
	return &Applier{Client: c, Scheme: scheme}
}

// Apply server-side-applies obj (GVK/Name/Namespace must already be set on it), stamping
// the platform.agentidp.io/managed label and — when owner is non-nil — a controller
// ownerRef to owner, then issuing the patch under this operator's field manager with
// forced ownership.
func (a *Applier) Apply(ctx context.Context, obj client.Object, owner client.Object) error {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[platformv1alpha1.LabelManaged] = "true"
	obj.SetLabels(labels)

	if owner != nil {
		if err := controllerutil.SetControllerReference(owner, obj, a.Scheme); err != nil {
			return err
		}
	}

	// client.Apply is deprecated in favor of client.Client.Apply(ctx, runtime.ApplyConfiguration,
	// ...), but that typed API requires a generated ApplyConfiguration wrapper per kind —
	// unstructured.Unstructured does not implement runtime.ApplyConfiguration, and upstream
	// projects (kagent, RayService, agent-sandbox, Argo) ship no such wrappers. The classic
	// Patch-based apply below is the only mechanism that works uniformly across typed and
	// unstructured objects, which this type's contract requires (see the package doc).
	return a.Patch(ctx, obj, client.Apply, //nolint:staticcheck // see comment above
		client.FieldOwner(platformv1alpha1.FieldManager),
		client.ForceOwnership,
	)
}
