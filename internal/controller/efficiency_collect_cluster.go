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
	"fmt"
	"maps"
	"slices"
	"time"

	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
)

// collectCluster judges the cluster itself, in the name of its PlatformInventory: accelerators nobody
// asks for, and RuntimeClasses whose sandboxes the scheduler does not count.
func (e *EfficiencyEvaluator) collectCluster(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	inv := &platformv1beta1.PlatformInventory{}
	if err := e.Client.Get(ctx, client.ObjectKey{Name: "cluster"}, inv); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	findings := s.idleAccelerators(inv)
	missing, err := e.missingOverhead(ctx, s, inv)
	if err != nil {
		return nil, err
	}
	return []targetResult{{owner: inv, findings: append(findings, missing...)}}, nil
}

// idleAccelerators judges each class of inv's accelerators.
func (s *evalSnapshot) idleAccelerators(inv *platformv1beta1.PlatformInventory) []platformv1beta1.EfficiencyFinding {
	classes := map[string]efficiency.AcceleratorObservation{}
	for _, a := range inv.Status.Accelerators {
		// The entry counts shares, and a GPU is not idle while any share of it is taken.
		// shortcut: one share taken hides the class's other shared GPUs, until the inventory counts shared GPUs too
		if a.Sharing != "none" && a.Requested > 0 {
			continue
		}
		o := classes[a.Class]
		o.Class, o.Allocatable, o.Requested = a.Class, o.Allocatable+a.Allocatable, o.Requested+a.Requested
		classes[a.Class] = o
	}
	maps.DeleteFunc(classes, func(_ string, o efficiency.AcceleratorObservation) bool { return o.Allocatable <= o.Requested })
	var idle int64
	for _, o := range classes {
		idle += o.Allocatable - o.Requested
	}

	out := make([]platformv1beta1.EfficiencyFinding, 0, len(classes))
	for _, class := range slices.Sorted(maps.Keys(classes)) {
		o := classes[class]
		since := s.heldSince(inv, string(platformv1beta1.FindingIdleAcceleratorCapacity), class)
		o.IdleFor = s.now.Sub(since)
		if s.idleGPU.Known {
			// shortcut: idle GPU cost split by count, per-class prices when the cost source reports them
			o.IdleGPUCost = efficiency.Known(s.idleGPU.Value * float64(o.Allocatable-o.Requested) / float64(idle))
		}
		out = append(out, observedSince(efficiency.AcceleratorFindings(o, s.windows), since)...)
	}
	return out
}

// missingOverhead judges the RuntimeClasses that SandboxClasses name.
func (e *EfficiencyEvaluator) missingOverhead(ctx context.Context, s *evalSnapshot, inv *platformv1beta1.PlatformInventory) ([]platformv1beta1.EfficiencyFinding, error) {
	var classes platformv1beta1.SandboxClassList
	if err := e.Client.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("listing SandboxClasses: %w", err)
	}
	named := map[string]bool{}
	for i := range classes.Items {
		if as := classes.Items[i].Spec.AgentSandbox; as != nil {
			named[as.RuntimeClassName] = true
		}
	}
	var out []platformv1beta1.EfficiencyFinding
	for _, name := range slices.Sorted(maps.Keys(named)) {
		rc := &nodev1.RuntimeClass{}
		if err := e.Client.Get(ctx, client.ObjectKey{Name: name}, rc); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("reading RuntimeClass %s: %w", name, err)
		} else if err != nil || rc.Overhead != nil {
			continue // a class that names one that does not exist says so itself
		}
		since := s.heldSince(inv, string(platformv1beta1.FindingMissingRuntimeOverhead), name)
		out = append(out, observedSince(efficiency.RuntimeClassFindings(
			efficiency.RuntimeClassObservation{Name: name, Unaccounted: s.now.Sub(since)}, s.windows), since)...)
	}
	return out, nil
}

// observedSince dates findings that share their type with others, which the evaluator cannot tell apart.
func observedSince(findings []platformv1beta1.EfficiencyFinding, since time.Time) []platformv1beta1.EfficiencyFinding {
	for i := range findings {
		findings[i].FirstObserved = metav1.NewTime(since)
	}
	return findings
}
