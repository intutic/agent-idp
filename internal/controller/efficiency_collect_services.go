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
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

// serviceSandbox matches the pod of a sandbox that a service made, by flavor: agent-sandbox names a
// pod after its Sandbox, and that after its claim, both of which the service's server names.
var serviceSandbox = map[platformv1beta1.SandboxServiceFlavor]*regexp.Regexp{
	platformv1beta1.SandboxServiceFlavorTrueForge: regexp.MustCompile(`^sbx-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`),
	platformv1beta1.SandboxServiceFlavorNative:    regexp.MustCompile(`^nsbx-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`),
}

// collectServices judges every SandboxService.
func (e *EfficiencyEvaluator) collectServices(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	var services platformv1beta1.SandboxServiceList
	if err := e.Client.List(ctx, &services); err != nil {
		return nil, fmt.Errorf("listing SandboxServices: %w", err)
	}
	var classes platformv1beta1.SandboxClassList
	if err := e.Client.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("listing SandboxClasses: %w", err)
	}
	external := map[string]bool{}
	for i := range classes.Items {
		external[classes.Items[i].Name] = classes.Items[i].Spec.Provider == platformv1beta1.SandboxProviderExternal
	}
	// These pods carry neither label of the snapshot's.
	var pods corev1.PodList
	if err := e.Reader.List(ctx, &pods, client.HasLabels{sandboxserver.LabelSandboxService}); err != nil {
		return nil, fmt.Errorf("listing the Pods of SandboxServices: %w", err)
	}
	type group struct {
		namespace string
		flavor    platformv1beta1.SandboxServiceFlavor
	}
	peers := map[group]int{}
	for i := range services.Items {
		peers[group{services.Items[i].Namespace, services.Items[i].Spec.Flavor}]++
	}

	out := make([]targetResult, 0, len(services.Items))
	for i := range services.Items {
		ss := &services.Items[i]
		if ss.DeletionTimestamp != nil {
			continue
		}
		o := efficiency.ServiceObservation{ReadyFor: s.readyFor(ss.Status.Conditions)}
		if !external[ss.Spec.ClassName] { // spec.resources does not size an external provider's sandboxes
			s.observeService(ss, pods.Items, peers[group{ss.Namespace, ss.Spec.Flavor}] == 1, &o)
		}
		findings, reason := efficiency.ServiceFindings(o, s.windows)
		out = append(out, targetResult{owner: ss, findings: findings, reason: reason, cost: o.Cost})
	}
	return out, nil
}

// observeService fills in what was measured about ss's sandboxes, given the pods of every service and
// whether ss is alone in its namespace with its flavor.
func (s *evalSnapshot) observeService(ss *platformv1beta1.SandboxService, all []corev1.Pod, alone bool, o *efficiency.ServiceObservation) {
	labelled := map[string]bool{}
	var pods []corev1.Pod
	for _, p := range all {
		if p.Namespace != ss.Namespace {
			continue
		}
		labelled[p.Name] = true
		if p.Labels[sandboxserver.LabelSandboxService] == ss.Name {
			pods = append(pods, p)
		}
	}
	// A sandbox lasts as long as its work, so most of those measured in the window are gone, and with
	// them the label that says whose they were.
	known := true
	for key := range s.util[signalMemPeak] {
		namespace, name, _ := strings.Cut(key, "/")
		if namespace != ss.Namespace || labelled[name] || !serviceSandbox[ss.Spec.Flavor].MatchString(name) {
			continue
		}
		// shortcut: services of one flavor in one namespace are not judged once a sandbox has gone, until the series carry the label
		known = alone
		pods = append(pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
	}
	if !known {
		return
	}

	o.CPURequest, o.MemRequest = *ss.Spec.Resources.Requests.Cpu(), *ss.Spec.Resources.Requests.Memory()
	o.CPUP95 = s.sample(signalCPUP95, pods, slices.Max[[]float64])
	o.MemPeak = s.sample(signalMemPeak, pods, slices.Max[[]float64])
	o.Cost = s.costOf(pods)
	if o.CPUP95.Known || o.MemPeak.Known {
		// Prometheus may have started long after the service did: count from the first usage seen.
		o.ReadyFor = min(o.ReadyFor, s.now.Sub(s.heldSince(ss, string(platformv1beta1.FindingOversizedRequests), "usage")))
	}
}

// readyFor is how long a target with these conditions has been Ready, zero when it is not.
func (s *evalSnapshot) readyFor(conditions []metav1.Condition) time.Duration {
	if c := meta.FindStatusCondition(conditions, platformv1beta1.ConditionReady); c != nil && c.Status == metav1.ConditionTrue {
		return s.now.Sub(c.LastTransitionTime.Time)
	}
	return 0
}
