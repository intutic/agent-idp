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

package sandboxclass

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func class(name, provider string, ready bool) *platformv1beta1.SandboxClass {
	c := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: platformv1beta1.SandboxClassSpec{Provider: provider}}
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	c.Status.Conditions = []metav1.Condition{{Type: ConditionReady, Status: status, Reason: "R", Message: "backend gone", ObservedGeneration: 1}}
	return c
}

func agent(harnessType string, enabled *bool, className string) *platformv1beta1.ManagedAgent {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	ma.Spec.Harness.Type = harnessType
	ma.Spec.Sandbox.Enabled = enabled
	ma.Spec.Sandbox.ClassName = className
	return ma
}

func TestFits(t *testing.T) {
	sub := class("sub", platformv1beta1.SandboxProviderSubstrate, true)
	as := class("as", platformv1beta1.SandboxProviderAgentSandbox, true)
	for _, tc := range []struct {
		name  string
		class *platformv1beta1.SandboxClass
		ma    *platformv1beta1.ManagedAgent
		fits  bool
	}{
		{"declarative on substrate", sub, agent(platformv1beta1.HarnessTypeDeclarative, nil, "sub"), true},
		{"byo on substrate", sub, agent(platformv1beta1.HarnessTypeCustom, ptr.To(false), "sub"), true},
		{"sandboxed on substrate", sub, agent(platformv1beta1.HarnessTypeCustom, ptr.To(true), "sub"), false},
		{"sandboxed on agent-sandbox", as, agent(platformv1beta1.HarnessTypeCustom, ptr.To(true), "as"), true},
		{"declarative on agent-sandbox", as, agent(platformv1beta1.HarnessTypeDeclarative, nil, "as"), false},
		{"byo on agent-sandbox", as, agent(platformv1beta1.HarnessTypeCustom, ptr.To(false), "as"), false},
		{"external", sub, agent(platformv1beta1.HarnessTypeExternal, nil, "sub"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Fits(tc.class, tc.ma)
			if (p == nil) != tc.fits {
				t.Fatalf("Fits = %v, want fits=%v", p, tc.fits)
			}
			if p != nil && p.Reason != ReasonProviderMismatch {
				t.Errorf("reason = %s", p.Reason)
			}
		})
	}
}

func TestReady(t *testing.T) {
	if p := Ready(class("c", platformv1beta1.SandboxProviderSubstrate, true)); p != nil {
		t.Errorf("Ready class: %v", p)
	}
	if p := Ready(class("c", platformv1beta1.SandboxProviderSubstrate, false)); p == nil || p.Reason != ReasonNotReady {
		t.Errorf("not-Ready class: %v", p)
	}
	stale := class("c", platformv1beta1.SandboxProviderSubstrate, true)
	stale.Generation = 2
	if p := Ready(stale); p != nil {
		t.Errorf("a Ready condition from before an edit counts until the class is checked again: %v", p)
	}
	staleDown := class("c", platformv1beta1.SandboxProviderSubstrate, false)
	staleDown.Generation = 2
	if p := Ready(staleDown); p == nil || p.Reason != ReasonNotReady {
		t.Errorf("a not-Ready condition from before an edit says unchecked: %v", p)
	}
	if p := Ready(&platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "new"}}); p == nil {
		t.Error("a class never checked is not Ready")
	}
}

func TestPermitsTenant(t *testing.T) {
	host := class("host", platformv1beta1.SandboxProviderAgentSandbox, true)
	host.Spec.Isolation = platformv1beta1.SandboxIsolationHostKernel
	boxed := class("boxed", platformv1beta1.SandboxProviderAgentSandbox, true)
	isolated := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "t"},
		Spec: platformv1beta1.TenantSpec{IsolationMode: platformv1beta1.IsolationModeCluster}}
	shared := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "s"}}
	if p := PermitsTenant(host, isolated); p == nil || p.Reason != ReasonIsolation {
		t.Errorf("host-kernel class, isolated tenant: %v", p)
	}
	if PermitsTenant(boxed, isolated) != nil || PermitsTenant(host, shared) != nil {
		t.Error("a sandboxed class, or a tenant that does not require isolation, is permitted")
	}
}

func TestResolve(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(class("sub", platformv1beta1.SandboxProviderSubstrate, true)).Build()
	ctx := context.Background()
	if got, p, err := Resolve(ctx, c, agent(platformv1beta1.HarnessTypeDeclarative, nil, "")); got != nil || p != nil || err != nil {
		t.Errorf("no class named: %v %v %v", got, p, err)
	}
	if got, p, err := Resolve(ctx, c, agent(platformv1beta1.HarnessTypeDeclarative, nil, "sub")); got == nil || p != nil || err != nil {
		t.Errorf("Ready, fitting class: %v %v %v", got, p, err)
	}
	if _, p, _ := Resolve(ctx, c, agent(platformv1beta1.HarnessTypeDeclarative, nil, "missing")); p == nil || p.Reason != ReasonNotFound {
		t.Errorf("missing class: %v", p)
	}
}
