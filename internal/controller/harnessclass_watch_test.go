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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestAgentsOfHarnessClass(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	agent := func(ns, name, typ string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: typ}}}
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		agent("team-a", "planner", "LangGraph"),
		agent("team-b", "writer", "langgraph"),
		agent("team-a", "coder", "OpenHands"),
		agent("team-a", "echo", "Custom"),
	)
	var indexer indexerRecorder
	if err := SetupIndexers(context.Background(), &indexer); err != nil {
		t.Fatal(err)
	}
	for _, idx := range indexer {
		builder = builder.WithIndex(idx.obj, idx.field, idx.extract)
	}
	c := builder.Build()

	reqs := agentsOfHarnessClass(c)(context.Background(), &platformv1beta1.HarnessClass{ObjectMeta: metav1.ObjectMeta{Name: "langgraph"}})
	got := map[string]bool{}
	for _, r := range reqs {
		got[r.Namespace+"/"+r.Name] = true
	}
	if len(got) != 2 || !got["team-a/planner"] || !got["team-b/writer"] {
		t.Errorf("langgraph requeues %v, want its two agents in both namespaces, whatever case their type is written in", got)
	}
}

// indexerRecorder is a client.FieldIndexer that records what SetupIndexers registers, so a fake
// client can be built with the operator's own indexes.
type indexerRecorder []struct {
	obj     client.Object
	field   string
	extract client.IndexerFunc
}

func (r *indexerRecorder) IndexField(_ context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	*r = append(*r, struct {
		obj     client.Object
		field   string
		extract client.IndexerFunc
	}{obj, field, extract})
	return nil
}
