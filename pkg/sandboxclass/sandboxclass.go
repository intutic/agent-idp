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

// Package sandboxclass resolves the SandboxClass an agent names and checks that the agent can run
// in it. Admission (internal/webhook) and the reconcilers (internal/controller) both call it, so
// the two cannot disagree; reconcile is the check that counts, since fleet spokes run without
// admission webhooks.
package sandboxclass

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// Reasons an agent cannot run in its SandboxClass, used as condition reasons.
const (
	ReasonNotFound         = "SandboxClassNotFound"
	ReasonNotReady         = "SandboxClassNotReady"
	ReasonProviderMismatch = "SandboxClassProviderMismatch"
	ReasonIsolation        = "SandboxClassIsolationDenied"
)

// ConditionReady is a SandboxClass's readiness condition.
const ConditionReady = "Ready"

// Problem is why an agent cannot run in the class it names.
type Problem struct {
	Reason  string
	Message string
}

func (p *Problem) Error() string { return p.Message }

// Get reads the SandboxClass ma names. It returns nil and no problem when ma names none.
func Get(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.SandboxClass, *Problem, error) {
	name := ma.Spec.Sandbox.ClassName
	if name == "" {
		return nil, nil, nil
	}
	class := &platformv1beta1.SandboxClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &Problem{ReasonNotFound, fmt.Sprintf(
				"sandbox.className names the SandboxClass %s, which does not exist on this cluster (kubectl get sandboxclasses)", name)}, nil
		}
		return nil, nil, fmt.Errorf("reading SandboxClass %s: %w", name, err)
	}
	return class, nil, nil
}

// Fits reports why ma cannot run in class, or nil. An agent-sandbox class needs the harness in
// agent-sandbox (sandbox.enabled); a substrate class runs through kagent 1.0, so it needs
// sandbox.enabled false. An External agent runs nowhere here.
func Fits(class *platformv1beta1.SandboxClass, ma *platformv1beta1.ManagedAgent) *Problem {
	if harness.RuntimeOf(ma) == harness.RuntimeExternal {
		return &Problem{ReasonProviderMismatch, fmt.Sprintf("an External agent runs off the platform and names no SandboxClass (sandbox.className %s)", class.Name)}
	}
	switch class.Spec.Provider {
	case platformv1beta1.SandboxProviderAgentSandbox:
		if !ma.Spec.Sandbox.IsEnabled() {
			if ma.Spec.Harness.Type == platformv1beta1.HarnessTypeDeclarative {
				return &Problem{ReasonProviderMismatch, fmt.Sprintf("SandboxClass %s runs agent-sandbox, and a Declarative harness runs in kagent: "+
					"use a Substrate class, or harness type Custom or a HarnessClass", class.Name)}
			}
			return &Problem{ReasonProviderMismatch, fmt.Sprintf("SandboxClass %s runs agent-sandbox: set sandbox.enabled: true", class.Name)}
		}
	case platformv1beta1.SandboxProviderSubstrate:
		if ma.Spec.Sandbox.IsEnabled() {
			return &Problem{ReasonProviderMismatch, fmt.Sprintf("SandboxClass %s is an Agent Substrate class, which runs the harness through kagent 1.0: "+
				"set sandbox.enabled: false (a Custom or class harness must also qualify as a kagent byo Harness)", class.Name)}
		}
	case platformv1beta1.SandboxProviderExternal:
		return &Problem{ReasonProviderMismatch, fmt.Sprintf("SandboxClass %s is an external class, which runs a SandboxService's sandboxes, "+
			"not an agent's harness (Sandbox Provider Contract v1alpha1)", class.Name)}
	default:
		return &Problem{ReasonProviderMismatch, fmt.Sprintf("SandboxClass %s names provider %q, which this operator does not run", class.Name, class.Spec.Provider)}
	}
	return nil
}

// Ready reports why class is not Ready on this cluster, or nil. A Ready condition from before the
// class's last edit still counts until it is checked again (seconds later), so editing a class does
// not briefly stop its agents; a not-Ready one from before the edit does not.
func Ready(class *platformv1beta1.SandboxClass) *Problem {
	c := meta.FindStatusCondition(class.Status.Conditions, ConditionReady)
	switch {
	case c != nil && c.Status == "True":
		return nil
	case c == nil || c.ObservedGeneration != class.Generation:
		return &Problem{ReasonNotReady, fmt.Sprintf("SandboxClass %s has not been checked on this cluster yet", class.Name)}
	default:
		return &Problem{ReasonNotReady, fmt.Sprintf("SandboxClass %s is not Ready on this cluster: %s", class.Name, c.Message)}
	}
}

// Resolve is what a reconciler runs: the class ma names, if it exists, fits ma and is Ready here.
// It returns nil and no problem when ma names no class.
func Resolve(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.SandboxClass, *Problem, error) {
	class, problem, err := Get(ctx, c, ma)
	if class == nil || problem != nil || err != nil {
		return nil, problem, err
	}
	if p := Fits(class, ma); p != nil {
		return nil, p, nil
	}
	if p := Ready(class); p != nil {
		return nil, p, nil
	}
	return class, nil, nil
}

// PermitsTenant reports why tenant may not run in class, or nil: a tenant whose isolationMode is
// not namespace needs a class that keeps off the host kernel, as the class's admin asserts it.
func PermitsTenant(class *platformv1beta1.SandboxClass, tenant *platformv1beta1.Tenant) *Problem {
	mode := tenant.Spec.IsolationMode
	if mode == "" || mode == platformv1beta1.IsolationModeNamespace || class.Spec.Isolation != platformv1beta1.SandboxIsolationHostKernel {
		return nil
	}
	return &Problem{ReasonIsolation, fmt.Sprintf("SandboxClass %s shares the host kernel (isolation %s), which tenant %q (isolationMode=%q) does not permit",
		class.Name, class.Spec.Isolation, tenant.Name, mode)}
}
