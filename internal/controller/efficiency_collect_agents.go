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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// efficiencyActivityWidth is how long one call counts as use. By the hour, a call an hour would look
// like constant use.
const efficiencyActivityWidth = 5 * time.Minute

// collectAgents judges every ManagedAgent that has a sandbox in this cluster.
func (e *EfficiencyEvaluator) collectAgents(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	var agents platformv1beta1.ManagedAgentList
	if err := e.Client.List(ctx, &agents); err != nil {
		return nil, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	var sessions platformv1beta1.AgentSessionList
	if err := e.Client.List(ctx, &sessions); err != nil {
		return nil, fmt.Errorf("listing AgentSessions: %w", err)
	}
	live := map[client.ObjectKey]int{}
	for i := range sessions.Items {
		if as := &sessions.Items[i]; as.Status.EndedAt == nil && as.DeletionTimestamp == nil {
			live[client.ObjectKey{Namespace: as.Namespace, Name: as.Spec.AgentRef}]++
		}
	}

	pods, err := e.sandboxPods(ctx)
	if err != nil {
		return nil, err
	}

	var failed *sourceError
	out := make([]targetResult, 0, len(agents.Items))
	for i := range agents.Items {
		ma := &agents.Items[i]
		if ma.DeletionTimestamp != nil {
			continue
		}
		if !ma.Spec.Sandbox.IsEnabled() || ma.Spec.Placement != nil {
			// A placed agent's sandboxes run on the member clusters, which judge them. Opted out in this
			// copy only: that removes the report from when it had a sandbox here.
			metav1.SetMetaDataAnnotation(&ma.ObjectMeta, platformv1beta1.AnnotationEfficiency, "ignore")
		}
		if ma.Annotations[platformv1beta1.AnnotationEfficiency] == "ignore" {
			out = append(out, targetResult{owner: ma})
			continue
		}
		o := efficiency.AgentObservation{
			ReadyFor:       s.workingFor(ma),
			TTLSeconds:     ma.Spec.Sandbox.TTLSeconds,
			RestartsOnIdle: !ma.Spec.Sandbox.SessionScoped() && !ma.Spec.Sandbox.SuspendsOnIdle(),
			WarmReplicas:   ma.Spec.Sandbox.WarmReplicas,
			Cost:           s.costOf(pods[client.ObjectKeyFromObject(ma)]),
		}
		s.observeSize(ma, &o)
		if o.TTLSeconds == 0 {
			o.TTLSeconds = int32(defaultSandboxTTL / time.Second)
		}
		if e.Usage != nil && failed == nil {
			if err := e.observeUsage(ctx, s, ma, live[client.ObjectKeyFromObject(ma)], &o); err != nil {
				failed = &sourceError{"Postgres", err}
			}
		}
		findings, reason := efficiency.AgentFindings(o, s.windows)
		out = append(out, targetResult{owner: ma, findings: findings, reason: reason, cost: o.Cost})
	}
	if failed != nil {
		return out, failed
	}
	return out, nil
}

// observeSize fills in what ma's sandboxes request and used, and the claims on its warm pool.
// shortcut: a sidecar's use counts as the harness's, tens of MiB too much: read the template's other
// requests once sandboxes under 256Mi are worth sizing.
func (s *evalSnapshot) observeSize(ma *platformv1beta1.ManagedAgent, o *efficiency.AgentObservation) {
	if ma.Spec.Sandbox.WarmPool != "" {
		return // another owner's pool and template
	}
	pool := ma.Namespace + "/" + sandbox.WarmPoolName(ma)
	if v, ok := s.util[signalClaimPeak][pool]; ok {
		o.ClaimPeak = efficiency.Known(v)
	}
	if v, ok := s.util[signalColdShare][pool]; ok {
		o.ColdShare = efficiency.Known(v)
	}
	requests := ma.Spec.Sandbox.Resources.Requests
	o.Size.CPURequest, o.Size.MemRequest = *requests.Cpu(), *requests.Memory()
	if o.Size.CPURequest.IsZero() && o.Size.MemRequest.IsZero() {
		return
	}
	// A sandbox started for a claim has its name, one adopted from the warm pool the pool's and five
	// characters more; both are known after the pod is gone.
	own := regexp.MustCompile("^" + regexp.QuoteMeta(ma.Name) + `(-session-[0-9a-f]{12})?-sandbox(-pool-[a-z0-9]{5})?$`)
	var pods []corev1.Pod
	for _, signal := range []string{signalCPUP95, signalMemPeak} {
		for key := range s.util[signal] {
			if namespace, name, _ := strings.Cut(key, "/"); namespace == ma.Namespace && own.MatchString(name) {
				pods = append(pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
			}
		}
	}
	o.Size.ReadyFor = o.ReadyFor
	if len(pods) == 0 {
		return
	}
	// Prometheus may have started long after the agent did: count from the first usage seen.
	o.Size.ReadyFor = min(o.ReadyFor, s.now.Sub(s.heldSince(ma, string(platformv1beta1.FindingOversizedRequests), "usage")))
	o.Size.CPUP95 = s.sample(signalCPUP95, pods, slices.Max[[]float64])
	o.Size.MemPeak = s.sample(signalMemPeak, pods, slices.Max[[]float64])
	o.Size.Cost = o.Cost
}

// sandboxPods is the pods of every agent's sandboxes, by agent and by name only. agent-sandbox puts
// neither the agent nor the claim on a pod, but the claim, which has the agent's label, says which
// Sandbox it got, and a pod is named after its Sandbox. A sandbox that finished keeps no claim, so
// its cost counts only when the next one takes over its name, as it does without a warm pool.
func (e *EfficiencyEvaluator) sandboxPods(ctx context.Context) (map[client.ObjectKey][]corev1.Pod, error) {
	var claims unstructured.UnstructuredList
	claims.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind(sandbox.SandboxClaimGVK.Kind + "List"))
	if err := e.Client.List(ctx, &claims, client.HasLabels{platformv1beta1.LabelAgent}); err != nil && !meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("listing SandboxClaims: %w", err)
	}
	pods := map[client.ObjectKey][]corev1.Pod{}
	for i := range claims.Items {
		c := &claims.Items[i]
		if name, ok := sandbox.ClaimSandboxName(c); ok {
			agent := client.ObjectKey{Namespace: c.GetNamespace(), Name: c.GetLabels()[platformv1beta1.LabelAgent]}
			pods[agent] = append(pods[agent], corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: c.GetNamespace(), Name: name}})
		}
	}
	return pods, nil
}

// workingFor is how long everything that ma's Ready is made of has been so, its sandbox left out:
// Ready itself starts over whenever the idle timeout ends the sandbox, every 30 minutes by default.
func (s *evalSnapshot) workingFor(ma *platformv1beta1.ManagedAgent) time.Duration {
	var since time.Time
	for _, t := range requiredConditionTypes(ma) {
		if t == platformv1beta1.ConditionSandboxReady {
			continue
		}
		c := meta.FindStatusCondition(ma.Status.Conditions, t)
		if c == nil || c.Status != metav1.ConditionTrue {
			return 0
		}
		if c.LastTransitionTime.After(since) {
			since = c.LastTransitionTime.Time
		}
	}
	return s.now.Sub(since)
}

// observeUsage fills in what the usage store recorded about ma, which has live sessions now.
// shortcut: two store reads per sandboxed agent per cycle, one grouped query when a cluster passes about 500 sandboxed agents
func (e *EfficiencyEvaluator) observeUsage(ctx context.Context, s *evalSnapshot, ma *platformv1beta1.ManagedAgent, live int, o *efficiency.AgentObservation) error {
	alias := litellm.KeyAlias(ma.Namespace, ma.Name)
	usage, err := askSource(ctx, func(ctx context.Context, window time.Duration) (metering.AgentUsage, error) {
		return e.Usage.SumByAgentSince(ctx, alias, s.now.Add(-window))
	}, s.windows.Sizing)
	if err != nil {
		return err
	}
	buckets, err := askSource(ctx, func(ctx context.Context, window time.Duration) ([]metering.Bucket, error) {
		return e.Usage.Buckets(ctx, alias, s.now.Add(-window), s.now, efficiencyActivityWidth)
	}, s.windows.Sizing)
	if err != nil {
		return err
	}
	active := 0
	for _, b := range buckets {
		if b.Calls > 0 {
			active++
		}
	}
	o.RunningHours = efficiency.Known(float64(usage.SandboxSeconds) / 3600)
	o.ActiveHours = efficiency.Known(float64(active) * efficiencyActivityWidth.Hours())
	o.SessionsSeen = efficiency.Known(float64(live + min(active, 1)))
	return nil
}
