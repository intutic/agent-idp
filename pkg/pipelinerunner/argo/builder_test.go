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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/pipelinerunner"
)

const (
	testOwnerName      = "qwen-0.5b"
	testOwnerKind      = "ModelArtifact"
	testOwnerNamespace = "default"
	testWfName         = "aidp-model-onboarding-abc12"
)

func TestBuildWorkflow(t *testing.T) {
	owner := pipelinerunner.OwnerRef{Kind: testOwnerKind, Namespace: testOwnerNamespace, Name: testOwnerName}
	wf := buildWorkflow("aidp-model-onboarding", DefaultNamespace,
		map[string]string{"artifactRef": testOwnerName, "sha256": "abc"}, owner, "")

	if wf.GetGenerateName() != "aidp-model-onboarding-" {
		t.Fatalf("generateName = %q, want %q", wf.GetGenerateName(), "aidp-model-onboarding-")
	}
	if wf.GetNamespace() != DefaultNamespace {
		t.Fatalf("namespace = %q, want %s", wf.GetNamespace(), DefaultNamespace)
	}
	if got, want := wf.GroupVersionKind(), WorkflowGVK; got != want {
		t.Fatalf("GVK = %v, want %v", got, want)
	}

	labels := wf.GetLabels()
	if labels[platformv1alpha1.LabelOwnerKind] != testOwnerKind ||
		labels[platformv1alpha1.LabelOwnerNamespace] != testOwnerNamespace ||
		labels[platformv1alpha1.LabelOwnerName] != testOwnerName {
		t.Fatalf("owner labels = %v, want %s/%s/%s", labels, testOwnerKind, testOwnerNamespace, testOwnerName)
	}
	if labels[platformv1alpha1.LabelManaged] != "true" {
		t.Fatalf("managed label = %q, want true", labels[platformv1alpha1.LabelManaged])
	}

	name, found, err := unstructured.NestedString(wf.Object, "spec", "workflowTemplateRef", "name")
	if err != nil || !found || name != "aidp-model-onboarding" {
		t.Fatalf("workflowTemplateRef.name = %q (found=%v err=%v), want aidp-model-onboarding", name, found, err)
	}
	clusterScope, _, _ := unstructured.NestedBool(wf.Object, "spec", "workflowTemplateRef", "clusterScope")
	if !clusterScope {
		t.Fatal("workflowTemplateRef.clusterScope = false, want true")
	}

	params, found, err := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters")
	if err != nil || !found || len(params) != 2 {
		t.Fatalf("arguments.parameters = %v (found=%v err=%v), want 2 entries", params, found, err)
	}
	// buildParameters sorts by name for deterministic output: artifactRef before sha256.
	first, _ := params[0].(map[string]any)
	if first["name"] != "artifactRef" || first["value"] != testOwnerName {
		t.Fatalf("params[0] = %v, want {name: artifactRef, value: %s}", first, testOwnerName)
	}
}

func TestBuildWorkflow_NoParams(t *testing.T) {
	wf := buildWorkflow("aidp-model-onboarding", DefaultNamespace, nil, pipelinerunner.OwnerRef{}, "")
	if _, found, _ := unstructured.NestedMap(wf.Object, "spec", "arguments"); found {
		t.Fatal("spec.arguments should be omitted entirely when there are no parameters")
	}
}

func TestBuildWorkflow_QueueNameSetsPodMetadataLabel(t *testing.T) {
	wf := buildWorkflow("aidp-model-onboarding", DefaultNamespace, nil, pipelinerunner.OwnerRef{}, "tenant-acme")
	got, found, err := unstructured.NestedString(wf.Object, "spec", "podMetadata", "labels", kueueQueueNameLabel)
	if err != nil || !found {
		t.Fatalf("spec.podMetadata.labels[%s]: found=%v err=%v", kueueQueueNameLabel, found, err)
	}
	if got != "tenant-acme" {
		t.Fatalf("%s = %q, want tenant-acme", kueueQueueNameLabel, got)
	}
}

func TestBuildWorkflow_NoQueueNameOmitsPodMetadata(t *testing.T) {
	wf := buildWorkflow("aidp-model-onboarding", DefaultNamespace, nil, pipelinerunner.OwnerRef{}, "")
	if _, found, _ := unstructured.NestedMap(wf.Object, "spec", "podMetadata"); found {
		t.Fatal("spec.podMetadata should be omitted entirely when queueName is empty")
	}
}

func TestBuildShutdownPatch(t *testing.T) {
	patch := buildShutdownPatch(testWfName, DefaultNamespace)
	if patch.GetName() != testWfName || patch.GetNamespace() != DefaultNamespace {
		t.Fatalf("patch identity = %s/%s, want %s/%s",
			patch.GetNamespace(), patch.GetName(), DefaultNamespace, testWfName)
	}
	shutdown, _, _ := unstructured.NestedString(patch.Object, "spec", "shutdown")
	if shutdown != terminateShutdownStrategy {
		t.Fatalf("spec.shutdown = %q, want %q", shutdown, terminateShutdownStrategy)
	}
}

func TestWorkflowPhase(t *testing.T) {
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedField(wf.Object, "Succeeded", "status", "phase")
	_ = unstructured.SetNestedField(wf.Object, "all good", "status", "message")

	phase, message := workflowPhase(wf)
	if phase != "Succeeded" || message != "all good" {
		t.Fatalf("workflowPhase = (%q, %q), want (Succeeded, all good)", phase, message)
	}
}

func TestWorkflowPhase_NotYetReconciled(t *testing.T) {
	wf := &unstructured.Unstructured{Object: map[string]any{}}
	phase, message := workflowPhase(wf)
	if phase != "" || message != "" {
		t.Fatalf("workflowPhase on a bare object = (%q, %q), want empty strings", phase, message)
	}
}
