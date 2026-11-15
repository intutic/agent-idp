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
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

func newInlineWorkflow(generateName string) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetGenerateName(generateName)
	wf.SetLabels(map[string]string{
		"platform.agentidp.io/owner-kind":      "AgentWorkflow",
		"platform.agentidp.io/owner-namespace": testOwnerNamespace,
		"platform.agentidp.io/owner-name":      testOwnerName,
	})
	_ = unstructured.SetNestedField(wf.Object, "main", "spec", "entrypoint")
	return wf
}

func TestRunner_SubmitInline(t *testing.T) {
	ctx := context.Background()
	r := &Runner{Client: newFakeClient(t), Namespace: DefaultNamespace}

	wf := newInlineWorkflow("risky-deploy-")
	ref, err := r.SubmitInline(ctx, wf, pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatalf("SubmitInline: %v", err)
	}
	if ref.Namespace != DefaultNamespace {
		t.Errorf("ref.Namespace = %q, want %s", ref.Namespace, DefaultNamespace)
	}
	if !strings.HasPrefix(ref.Name, "risky-deploy-") {
		t.Errorf("ref.Name = %q, want the generateName prefix preserved", ref.Name)
	}

	// The SAME owner-label lookup every other Runner method already uses must find it —
	// SubmitInline doesn't re-stamp labels itself, so this also pins that the caller
	// (pkg/agentworkflow.Compile) is the one responsible for setting them correctly.
	owner := pipelinerunner.OwnerRef{Kind: "AgentWorkflow", Namespace: testOwnerNamespace, Name: testOwnerName}
	found, ok, err := r.FindByOwner(ctx, owner)
	if err != nil || !ok {
		t.Fatalf("FindByOwner after SubmitInline: found=%v err=%v, want found=true", ok, err)
	}
	if found != ref {
		t.Fatalf("FindByOwner returned %+v, want %+v", found, ref)
	}
}

func TestRunner_SubmitInline_QueueLabel(t *testing.T) {
	ctx := context.Background()
	r := &Runner{Client: newFakeClient(t), Namespace: DefaultNamespace}

	wf := newInlineWorkflow("queued-")
	ref, err := r.SubmitInline(ctx, wf, pipelinerunner.SubmitOptions{QueueName: "team-a-queue"})
	if err != nil {
		t.Fatalf("SubmitInline: %v", err)
	}

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	queueName, found, err := unstructured.NestedString(got.Object, "spec", "podMetadata", "labels", kueueQueueNameLabel)
	if err != nil || !found {
		t.Fatalf("spec.podMetadata.labels[%s] not found: found=%v err=%v", kueueQueueNameLabel, found, err)
	}
	if queueName != "team-a-queue" {
		t.Errorf("queue label = %q, want team-a-queue", queueName)
	}
}

func TestRunner_Resume(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)
	_ = unstructured.SetNestedMap(wf.Object, map[string]any{
		testWfName + "-gate": map[string]any{
			"displayName": "deploy-approval",
			"type":        "Suspend",
			"phase":       "Running",
		},
	}, "status", "nodes")

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	if err := r.Resume(ctx, ref, "deploy-approval"); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(WorkflowGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "nodes", testWfName+"-gate", "phase")
	if phase != "Succeeded" {
		t.Errorf("node phase after Resume = %q, want Succeeded", phase)
	}
	if _, found, _ := unstructured.NestedString(got.Object, "status", "nodes", testWfName+"-gate", "finishedAt"); !found {
		t.Error("expected finishedAt to be set after Resume")
	}
}

func TestRunner_Resume_NodeNotSuspended(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)
	_ = unstructured.SetNestedMap(wf.Object, map[string]any{
		testWfName + "-gate": map[string]any{
			"displayName": "deploy-approval",
			"type":        "Suspend",
			"phase":       "Succeeded", // already resolved
		},
	}, "status", "nodes")

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	if err := r.Resume(ctx, ref, "deploy-approval"); err == nil {
		t.Error("Resume() on an already-resolved node = nil error, want an error")
	}
}

func TestRunner_Resume_NodeNotFound(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	if err := r.Resume(ctx, ref, "does-not-exist"); err == nil {
		t.Error("Resume() on a nonexistent node = nil error, want an error")
	}
}

func TestRunner_Nodes(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)
	_ = unstructured.SetNestedMap(wf.Object, map[string]any{
		testWfName + "-plan": map[string]any{
			"displayName": "plan",
			"type":        "Pod",
			"phase":       "Succeeded",
			"startedAt":   "2026-08-31T10:00:00Z",
			"finishedAt":  "2026-08-31T10:00:05Z",
			"outputs": map[string]any{
				"parameters": []any{
					map[string]any{"name": "output", "value": "planned it"},
				},
			},
		},
		testWfName + "-gate": map[string]any{
			"displayName": "deploy-approval",
			"type":        "Suspend",
			"phase":       "Running",
		},
		testWfName + "-noname": map[string]any{
			"type":  "Pod",
			"phase": "Pending",
		},
	}, "status", "nodes")

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	nodes, err := r.Nodes(ctx, ref)
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("len(nodes) = %d, want 2 (the displayName-less node must be skipped)", len(nodes))
	}

	plan, ok := nodes["plan"]
	if !ok {
		t.Fatal(`nodes["plan"] missing`)
	}
	if plan.Type != "Pod" || plan.Phase != "Succeeded" {
		t.Errorf("plan node = %+v, want type=Pod phase=Succeeded", plan)
	}
	if plan.StartedAt == nil || plan.FinishedAt == nil {
		t.Fatalf("plan node timestamps = %+v, want both set", plan)
	}
	if plan.Outputs["output"] != "planned it" {
		t.Errorf(`plan.Outputs["output"] = %q, want "planned it"`, plan.Outputs["output"])
	}

	gate, ok := nodes["deploy-approval"]
	if !ok {
		t.Fatal(`nodes["deploy-approval"] missing`)
	}
	if gate.Type != "Suspend" || gate.Phase != "Running" {
		t.Errorf("gate node = %+v, want type=Suspend phase=Running", gate)
	}
	if gate.StartedAt != nil {
		t.Errorf("gate.StartedAt = %v, want nil (no startedAt in fixture)", gate.StartedAt)
	}
	if len(gate.Outputs) != 0 {
		t.Errorf("gate.Outputs = %v, want empty (a Suspend node declares none)", gate.Outputs)
	}
}

func TestRunner_Nodes_NotYetReconciled(t *testing.T) {
	ctx := context.Background()
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(testWfName)
	wf.SetNamespace(DefaultNamespace)

	r := &Runner{Client: newFakeClient(t, wf), Namespace: DefaultNamespace}
	ref := pipelinerunner.RunRef{Name: testWfName, Namespace: DefaultNamespace}

	nodes, err := r.Nodes(ctx, ref)
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	if len(nodes) != 0 {
		t.Errorf("len(nodes) = %d, want 0 before Argo has reconciled the Workflow at all", len(nodes))
	}
}

// With an instance ID every Workflow carries Argo's controller-instance label, by either path,
// and lookups still find a run submitted before the ID was set.
func TestRunner_InstanceID(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t)
	before := &Runner{Client: c, Namespace: DefaultNamespace}
	old, err := before.SubmitInline(ctx, newInlineWorkflow("old-"), pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Client: c, Namespace: DefaultNamespace, InstanceID: "agentidp"}
	owner := pipelinerunner.OwnerRef{Kind: "AgentWorkflow", Namespace: testOwnerNamespace, Name: testOwnerName}
	if found, ok, err := r.FindByOwner(ctx, owner); err != nil || !ok || found != old {
		t.Fatalf("a run from before the ID: found=%+v ok=%v err=%v", found, ok, err)
	}
	inline, err := r.SubmitInline(ctx, newInlineWorkflow("new-"), pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := r.Submit(ctx, "finetune", nil, pipelinerunner.OwnerRef{Kind: "ModelBuild", Namespace: "ns", Name: "b"}, pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []pipelinerunner.RunRef{inline, tmpl} {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(WorkflowGVK)
		if err := c.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, got); err != nil {
			t.Fatal(err)
		}
		if got.GetLabels()[InstanceIDLabel] != "agentidp" {
			t.Errorf("%s: labels %v", ref.Name, got.GetLabels())
		}
	}
}
