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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// newFakeClient registers the Workflow(List) GVKs as unstructured kinds — the fake
// client's tracker needs a scheme that maps a GVK to its List kind even for CRDs with no
// generated Go types, which is exactly this adapter's SSA-discipline point (see the
// package doc): every object here is unstructured.Unstructured/UnstructuredList, never a
// typed argoproj/argo-workflows struct.
func newFakeClient(t *testing.T, initObjs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(WorkflowGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(WorkflowListGVK, &unstructured.UnstructuredList{})
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjs...).Build()
}

func TestRunner_SubmitThenFindByOwner(t *testing.T) {
	ctx := context.Background()
	r := &Runner{Client: newFakeClient(t), Namespace: DefaultNamespace}
	owner := pipelinerunner.OwnerRef{Kind: testOwnerKind, Namespace: testOwnerNamespace, Name: testOwnerName}

	if _, found, err := r.FindByOwner(ctx, owner); err != nil || found {
		t.Fatalf("FindByOwner before Submit: found=%v err=%v, want found=false", found, err)
	}

	ref, err := r.Submit(ctx, "aidp-model-onboarding", map[string]string{"source-ref": testOwnerName}, owner, pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if ref.Namespace != DefaultNamespace {
		t.Fatalf("ref.Namespace = %q, want %s", ref.Namespace, DefaultNamespace)
	}

	found, ok, err := r.FindByOwner(ctx, owner)
	if err != nil || !ok {
		t.Fatalf("FindByOwner after Submit: found=%v err=%v, want found=true", ok, err)
	}
	if found != ref {
		t.Fatalf("FindByOwner returned %+v, want %+v", found, ref)
	}
}

// An owner deleted and created again under the same name gets a new UID, and must not adopt
// its predecessor's run (and so its results).
func TestRunner_FindByOwnerIgnoresAPredecessorsRun(t *testing.T) {
	ctx := context.Background()
	r := &Runner{Client: newFakeClient(t), Namespace: DefaultNamespace}
	before := pipelinerunner.OwnerRef{Kind: testOwnerKind, Namespace: testOwnerNamespace, Name: testOwnerName, UID: "uid-before"}
	if _, err := r.Submit(ctx, "aidp-model-onboarding", nil, before, pipelinerunner.SubmitOptions{}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	after := before
	after.UID = "uid-after"
	if _, found, err := r.FindByOwner(ctx, after); err != nil || found {
		t.Fatalf("a recreated owner found its predecessor's run: found=%v err=%v", found, err)
	}
	if _, found, err := r.FindByOwner(ctx, before); err != nil || !found {
		t.Fatalf("the owner that submitted the run finds it: found=%v err=%v", found, err)
	}
}

func TestRunner_Status(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)
	_ = unstructured.SetNestedField(wf.Object, "Running", "status", "phase")

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	phase, _, err := r.Status(ctx, ref)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if phase != pipelinerunner.PhaseRunning {
		t.Fatalf("phase = %q, want %q", phase, pipelinerunner.PhaseRunning)
	}
}

// TestRunner_Outputs_ReadsEntrypointNode pins the real bug found live (Aug 2026): Argo has
// no top-level status.outputs field at all — a run's output parameters live under
// status.nodes[<id>].outputs, where the entrypoint node's id always equals the Workflow's
// own metadata.name. Every ModelArtifact silently "succeeded" with a blank checksum/
// license until Outputs read the right path; this test constructs the real shape Argo
// produces (confirmed by inspecting a live Workflow object) so a future refactor can't
// silently regress back to reading status.outputs.
func TestRunner_Outputs_ReadsEntrypointNode(t *testing.T) {
	ctx := context.Background()

	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)
	_ = unstructured.SetNestedField(wf.Object, "Succeeded", "status", "phase")
	_ = unstructured.SetNestedSlice(wf.Object, []any{
		map[string]any{jsonKeyName: "sha256", jsonKeyValue: "b3a114d7"},
		map[string]any{jsonKeyName: "license", jsonKeyValue: "mit"},
	}, "status", "nodes", testWfName, "outputs", "parameters")

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	outputs, err := r.Outputs(ctx, ref)
	if err != nil {
		t.Fatalf("Outputs: %v", err)
	}
	if outputs["sha256"] != "b3a114d7" || outputs["license"] != "mit" {
		t.Fatalf("Outputs = %v, want {sha256: b3a114d7, license: mit}", outputs)
	}
}

func TestRunner_Outputs_NoNodesYet(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	outputs, err := r.Outputs(ctx, ref)
	if err != nil {
		t.Fatalf("Outputs: %v", err)
	}
	if len(outputs) != 0 {
		t.Fatalf("Outputs = %v, want empty map", outputs)
	}
}

func TestRunner_Cancel_SetsShutdown(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)

	fc := newFakeClient(t, wf)
	r := &Runner{Client: fc, Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	if err := r.Cancel(ctx, ref); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(WorkflowGVK)
	if err := fc.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, got); err != nil {
		t.Fatalf("Get after Cancel: %v", err)
	}
	shutdown, _, _ := unstructured.NestedString(got.Object, "spec", "shutdown")
	if shutdown != terminateShutdownStrategy {
		t.Fatalf("spec.shutdown = %q, want %q", shutdown, terminateShutdownStrategy)
	}
}

func TestRunner_Cancel_MissingWorkflowIsIdempotent(t *testing.T) {
	ctx := context.Background()
	r := &Runner{Client: newFakeClient(t), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: "does-not-exist", Namespace: DefaultNamespace}

	if err := r.Cancel(ctx, ref); err != nil {
		t.Fatalf("Cancel on a missing Workflow should be a no-op, got: %v", err)
	}
}
