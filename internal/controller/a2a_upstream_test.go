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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
)

func TestA2AUpstreamVersions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	legacy := &platformv1beta1.HarnessClass{ObjectMeta: metav1.ObjectMeta{Name: "legacy"},
		Spec: platformv1beta1.HarnessClassSpec{Capabilities: platformv1beta1.HarnessClassCapabilities{A2AVersions: []string{"0.3"}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build()
	agent := func(typ string, sandboxed bool) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a"},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: typ},
				Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(sandboxed)}}}
	}
	both := []string{"1.0", "0.3"}
	for _, tc := range []struct {
		name string
		api  kagent.API
		ma   *platformv1beta1.ManagedAgent
		want []string
	}{
		{"kagent 1.0 Declarative: the router's bridge", kagent.V1alpha3, agent("Declarative", false), both},
		{"kagent 1.0 byo Harness: the router's bridge", kagent.V1alpha3, agent("legacy", false), both},
		{"kagent 0.10 Declarative: kagent's own server", kagent.V1alpha2, agent("Declarative", false), []string{"0.3"}},
		{"kagent 0.10 BYO Custom image: the contract's both", kagent.V1alpha2, agent("Custom", false), both},
		{"kagent 0.10 BYO class harness: what its class says", kagent.V1alpha2, agent("legacy", false), []string{"0.3"}},
		{"sandboxed class harness: what its class says", kagent.V1alpha3, agent("legacy", true), []string{"0.3"}},
		{"a class not yet there: nothing to translate for", kagent.V1alpha3, agent("missing", true), both},
	} {
		got, err := a2aUpstreamVersions(context.Background(), c, tc.api, tc.ma)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}
