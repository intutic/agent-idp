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

package argo

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// Argo's own status.phase wire values (argoproj.io/v1alpha1: WorkflowUnknown is the empty
// string, before the workflow controller has reconciled it at all).
const (
	argoPhaseUnknown   = ""
	argoPhasePending   = "Pending"
	argoPhaseRunning   = "Running"
	argoPhaseSucceeded = "Succeeded"
	argoPhaseFailed    = "Failed"
	argoPhaseError     = "Error"
)

// Runner implements pipelinerunner.Runner against Argo Workflows.
type Runner struct {
	Client client.Client

	// Namespace is where Workflow runs are submitted. Defaults to DefaultNamespace when
	// empty.
	Namespace string

	// InstanceID, when set, is stamped on every Workflow this runner creates
	// (InstanceIDLabel), so only the Argo controller configured with the same instanceID runs
	// it: another Argo in the cluster (Kubeflow Pipelines', Data Science Pipelines') leaves it
	// alone, and this one leaves theirs. Lookups do not filter on it: a run submitted before
	// the ID was set must still be found.
	InstanceID string
}

// InstanceIDLabel is Argo's controller-instance label.
const InstanceIDLabel = "workflows.argoproj.io/controller-instanceid"

// stampInstance labels wf with the runner's instance ID, when it has one.
func (r *Runner) stampInstance(wf *unstructured.Unstructured) {
	if r.InstanceID == "" {
		return
	}
	labels := wf.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[InstanceIDLabel] = r.InstanceID
	wf.SetLabels(labels)
}

var _ pipelinerunner.Runner = (*Runner)(nil)

func (r *Runner) namespace() string {
	if r.Namespace != "" {
		return r.Namespace
	}
	return DefaultNamespace
}

// Submit creates a Workflow referencing the ClusterWorkflowTemplate named templateRef.
func (r *Runner) Submit(
	ctx context.Context, templateRef string, params map[string]string,
	owner pipelinerunner.OwnerRef, opts pipelinerunner.SubmitOptions,
) (pipelinerunner.RunRef, error) {
	wf := buildWorkflow(templateRef, r.namespace(), params, owner, opts.QueueName)
	r.stampInstance(wf)
	if err := r.Client.Create(ctx, wf); err != nil {
		return pipelinerunner.RunRef{}, fmt.Errorf("creating Workflow from template %q: %w", templateRef, err)
	}
	return pipelinerunner.RunRef{Name: wf.GetName(), Namespace: wf.GetNamespace()}, nil
}

// SubmitInline creates wf as-is (namespace and, when set, the Kueue queue-name label
// applied on top — see applySubmitOptions) — the counterpart to Submit for a caller (M19's
// AgentWorkflowReconciler, via pkg/agentworkflow.Compile) that builds its OWN full,
// standalone spec.entrypoint/templates rather than referencing one fixed
// ClusterWorkflowTemplate. wf is expected to already carry its own owner-attribution
// labels (pkg/agentworkflow.Compile sets them directly, since it already has the owning
// AgentWorkflow's identity in hand) — this method does not re-stamp or validate them, only
// FindByOwner's/Status's/Outputs's/Cancel's shared label-based lookup convention requires
// them to be present and correct for this run to ever be found again.
func (r *Runner) SubmitInline(ctx context.Context, wf *unstructured.Unstructured, opts pipelinerunner.SubmitOptions) (pipelinerunner.RunRef, error) {
	applySubmitOptions(wf, r.namespace(), opts)
	r.stampInstance(wf)
	if err := r.Client.Create(ctx, wf); err != nil {
		return pipelinerunner.RunRef{}, fmt.Errorf("creating inline Workflow %q: %w", wf.GetGenerateName(), err)
	}
	return pipelinerunner.RunRef{Name: wf.GetName(), Namespace: wf.GetNamespace()}, nil
}

// Resume patches ref's suspend node named nodeName (matched by Argo's own
// status.nodes[].displayName, which mirrors a DAG task's `name` verbatim) from suspended
// (Running) to Succeeded — the same mutation `argo resume
// --node-field-selector displayName=<nodeName>` performs, letting Argo's own controller
// continue the workflow past it on its next reconcile. Returns an error, not a no-op, when
// nodeName isn't found or isn't currently suspended: AgentWorkflowReconciler only calls
// this once, right after observing the gate IS suspended, so either case means real state
// has moved on since that observation (a race, or a caller bug) and deserves a visible
// error rather than a silently-ignored call.
func (r *Runner) Resume(ctx context.Context, ref pipelinerunner.RunRef, nodeName string) error {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, wf); err != nil {
		return fmt.Errorf("getting Workflow %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	nodeID, err := findSuspendedNodeID(wf, nodeName)
	if err != nil {
		return err
	}

	patch := buildResumePatch(nodeID, time.Now())
	if err := r.Client.Patch(ctx, wf, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("resuming node %q on Workflow %s/%s: %w", nodeName, ref.Namespace, ref.Name, err)
	}
	return nil
}

// FindByOwner lists Workflows in this Runner's namespace carrying owner's labels (see
// buildWorkflow), its UID's too when set, and returns the most recently created one. Multiple matches are only
// possible after a crash/retry race between a reconciler's own FindByOwner and Submit
// calls; picking the newest is a deterministic, safe tie-break — the older run(s) are
// abandoned but harmless (Argo's own TTL/retention GCs them).
func (r *Runner) FindByOwner(ctx context.Context, owner pipelinerunner.OwnerRef) (pipelinerunner.RunRef, bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(WorkflowListGVK)
	match := client.MatchingLabels{
		platformv1beta1.LabelOwnerKind:      owner.Kind,
		platformv1beta1.LabelOwnerNamespace: owner.Namespace,
		platformv1beta1.LabelOwnerName:      owner.Name,
	}
	if owner.UID != "" {
		match[platformv1beta1.LabelOwnerUID] = owner.UID
	}
	err := r.Client.List(ctx, list, client.InNamespace(r.namespace()), match)
	if err != nil {
		return pipelinerunner.RunRef{}, false, fmt.Errorf("listing Workflows for owner %+v: %w", owner, err)
	}
	if len(list.Items) == 0 {
		return pipelinerunner.RunRef{}, false, nil
	}

	newest := list.Items[0]
	for _, item := range list.Items[1:] {
		if item.GetCreationTimestamp().After(newest.GetCreationTimestamp().Time) {
			newest = item
		}
	}
	return pipelinerunner.RunRef{Name: newest.GetName(), Namespace: newest.GetNamespace()}, true, nil
}

// Outputs reads ref's entrypoint-node output parameters into a name->value map. Argo has
// no top-level status.outputs field at all (verified live, Aug 2026 — a wrong assumption
// this originally shipped with, caught because every ModelArtifact "succeeded" with a
// silently blank checksum/license instead of erroring): a Workflow's outputs live under
// status.nodes[<id>].outputs, and the entrypoint (root) node's id always equals the
// Workflow's own metadata.name, regardless of whether the entrypoint is a plain container
// or a steps/dag template that bubbles up its children's outputs.
func (r *Runner) Outputs(ctx context.Context, ref pipelinerunner.RunRef) (map[string]string, error) {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, wf); err != nil {
		return nil, fmt.Errorf("getting Workflow %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	params, found, err := unstructured.NestedSlice(wf.Object, "status", "nodes", ref.Name, "outputs", "parameters")
	if err != nil || !found {
		return map[string]string{}, nil
	}

	out := make(map[string]string, len(params))
	for _, p := range params {
		entry, ok := p.(map[string]any)
		if !ok {
			continue
		}
		name, _ := entry[jsonKeyName].(string)
		value, _ := entry[jsonKeyValue].(string)
		if name != "" {
			out[name] = value
		}
	}
	return out, nil
}

// Nodes returns every node in ref's Workflow, keyed by displayName — which mirrors a DAG
// task's own `name` field verbatim and is therefore unique within one workflow (see
// findSuspendedNodeID's identical doc) — letting a caller (M19's AgentWorkflowReconciler)
// look up one step's own run-agent task, or its approval-gate suspend task, by the exact
// name pkg/agentworkflow.Compile gave it. Returns an empty map, not an error, before Argo's
// controller has reconciled the Workflow at all (status.nodes doesn't exist yet) — matching
// Status's own "no status yet = not started" convention rather than a special not-found
// case every caller would need to handle separately.
func (r *Runner) Nodes(ctx context.Context, ref pipelinerunner.RunRef) (map[string]NodeStatus, error) {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, wf); err != nil {
		return nil, fmt.Errorf("getting Workflow %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	return parseNodes(wf), nil
}

// Status returns ref's current phase and status.message, translated from Argo's own
// phase vocabulary. A Workflow the controller hasn't reconciled yet reports an empty
// status.phase — mapped to PhasePending, matching every other not-yet-started case, not a
// distinct "unknown" state the caller would need to special-case.
func (r *Runner) Status(ctx context.Context, ref pipelinerunner.RunRef) (pipelinerunner.Phase, string, error) {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, wf); err != nil {
		return "", "", fmt.Errorf("getting Workflow %s/%s: %w", ref.Namespace, ref.Name, err)
	}

	argoPhase, message := workflowPhase(wf)
	switch argoPhase {
	case argoPhaseUnknown, argoPhasePending:
		return pipelinerunner.PhasePending, message, nil
	case argoPhaseRunning:
		return pipelinerunner.PhaseRunning, message, nil
	case argoPhaseSucceeded:
		return pipelinerunner.PhaseSucceeded, message, nil
	case argoPhaseFailed, argoPhaseError:
		return pipelinerunner.PhaseFailed, message, nil
	default:
		// A future Argo release adding a phase this adapter doesn't know about should
		// fail safe (Failed, surfaced to the caller with the raw phase in the message),
		// not silently report Pending forever.
		return pipelinerunner.PhaseFailed, fmt.Sprintf("unrecognized Argo phase %q: %s", argoPhase, message), nil
	}
}

// Cancel requests termination of ref via Argo's spec.shutdown=Terminate convention.
// Idempotent: patching an already-terminated or already-completed Workflow is a no-op on
// Argo's side, and patching one that no longer exists is treated as already-cancelled.
func (r *Runner) Cancel(ctx context.Context, ref pipelinerunner.RunRef) error {
	patch := buildShutdownPatch(ref.Name, ref.Namespace)
	// SAFE ONLY BECAUSE Submit uses Create, not SSA. This is a PARTIAL apply (spec.shutdown
	// and nothing else) under the shared platformv1beta1.FieldManager: server-side apply
	// removes fields the applying manager previously owned but has now omitted, so if that
	// manager also owned the rest of this Workflow, cancelling one would strip its whole
	// spec. It does not own them today — Submit/SubmitInline create the Workflow, so those
	// fields belong to the create's manager, and an apply can only remove what it owns.
	// Converting Submit to an SSA apply under this same manager would turn Cancel into a
	// spec-wiping call; give it its own manager first. ToolBindingReconciler hit exactly
	// this and carved out toolBindingFieldManager — see its doc for the live failure.
	//
	// client.Apply is deprecated in favor of a typed ApplyConfiguration API that
	// unstructured.Unstructured doesn't implement — see internal/controller/ssa.go's
	// Applier.Apply for the identical, more-detailed rationale this mirrors.
	err := r.Client.Patch(ctx, patch, client.Apply, //nolint:staticcheck
		client.FieldOwner(platformv1beta1.FieldManager), client.ForceOwnership)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("cancelling Workflow %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	return nil
}
