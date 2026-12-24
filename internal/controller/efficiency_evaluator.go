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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

const (
	// efficiencySourceTimeout bounds one call to a source.
	efficiencySourceTimeout = 10 * time.Second
	// efficiencyHeadroom is what a recommended size adds to the observed peak.
	efficiencyHeadroom = 1.2
	// maxEfficiencyFindings is what the EfficiencyReport schema admits.
	maxEfficiencyFindings = 8
	// EventReasonEfficiencyFinding is the Event on a target that has a finding it did not have.
	EventReasonEfficiencyFinding = "EfficiencyFinding"
)

// The signals of evalSnapshot.util, one per EfficiencyUtilization method.
const (
	signalRequests        = "Requests"
	signalPeakConcurrent  = "PeakConcurrent"
	signalWaitingFraction = "WaitingFraction"
	signalGPUUtil         = "GPUUtil"
	signalGPUMemPeak      = "GPUMemPeakFraction"
	signalCPUP95          = "CPUP95"
	signalMemPeak         = "MemPeak"
	signalSeen            = "Seen"
	signalPromptTokens    = "PromptTokens"
	signalOutputTokens    = "OutputTokens"
	signalClaimPeak       = "ClaimPeak" // this and the next by "namespace/warm pool"
	signalColdShare       = "ColdShare"
)

// efficiencyMessages says what the reason on a report's Evaluated condition means.
var efficiencyMessages = map[string]string{
	platformv1beta1.ReasonNoTrafficSignal:     "Prometheus has neither a request count nor a GPU utilization for this target's pods.",
	platformv1beta1.ReasonNoUtilizationSource: "Nothing measures what this target uses.",
	platformv1beta1.ReasonWindowNotElapsed:    "The target has not been ready, or measured, for long enough to judge.",
}

// EfficiencyUtilization answers how busy pods were, by "namespace/pod". promq.Client satisfies it.
type EfficiencyUtilization interface {
	Requests(ctx context.Context, window time.Duration) (map[string]float64, error)
	PeakConcurrent(ctx context.Context, window time.Duration) (map[string]float64, error)
	WaitingFraction(ctx context.Context, window time.Duration) (map[string]float64, error)
	GPUUtil(ctx context.Context, window time.Duration) (map[string]float64, error)
	GPUMemPeakFraction(ctx context.Context, window time.Duration) (map[string]float64, error)
	CPUP95(ctx context.Context, window time.Duration) (map[string]float64, error)
	MemPeak(ctx context.Context, window time.Duration) (map[string]float64, error)
	Seen(ctx context.Context, window time.Duration) (map[string]float64, error)
	PromptTokens(ctx context.Context, window time.Duration) (map[string]float64, error)
	OutputTokens(ctx context.Context, window time.Duration) (map[string]float64, error)
	ClaimPeak(ctx context.Context, window time.Duration) (map[string]float64, error)
	ColdShare(ctx context.Context, window time.Duration) (map[string]float64, error)
}

// EfficiencyCosts answers what pods cost. costsource.Client satisfies it.
type EfficiencyCosts interface {
	PodCosts(ctx context.Context, window time.Duration) (map[string]efficiency.Cost, error)
	IdleGPUCost(ctx context.Context, window time.Duration) (efficiency.Sample, error)
}

// EfficiencyPrices answers what the model router's models cost. litellm.Client satisfies it.
type EfficiencyPrices interface {
	ModelPrices(ctx context.Context) (map[string]litellm.ModelPrice, error)
}

// EfficiencyUsage answers what agents ran and called. metering.Store satisfies it.
type EfficiencyUsage interface {
	SumByAgentSince(ctx context.Context, agent string, since time.Time) (metering.AgentUsage, error)
	Buckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.Bucket, error)
}

// EfficiencyEvaluator is the leader-elected Runnable that judges every target once per
// Settings.Interval and keeps one EfficiencyReport for each, writing only what changed.
type EfficiencyEvaluator struct {
	Client client.Client
	// Reader lists pods past the cache, which would otherwise start watching every pod.
	Reader   client.Reader
	Recorder record.EventRecorder
	// Namespace holds the reports about cluster-scoped targets.
	Namespace string
	Settings  EfficiencySettings
	// Utilization, Costs, Usage and Prices are nil when the source is not configured.
	Utilization EfficiencyUtilization
	Costs       EfficiencyCosts
	Usage       EfficiencyUsage
	Prices      EfficiencyPrices
	// StandaloneToZero is whether this operator's Standalone pools can scale to zero.
	StandaloneToZero bool
	// Mirror, when set, gets this cluster's reports after each cycle.
	Mirror func(ctx context.Context, reports []platformv1beta1.EfficiencyReport) error
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=efficiencyreports,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=efficiencyreports/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceslices;resourceclaims,verbs=get;list;watch

// evalSnapshot is everything one cycle judges from, read once.
type evalSnapshot struct {
	now     time.Time
	windows efficiency.Windows
	// standaloneToZero is the evaluator's.
	standaloneToZero bool

	pods    []corev1.Pod                  // every pool's pod
	util    map[string]map[string]float64 // signal -> "namespace/pod" -> value; a nil inner map: no such source
	costs   map[string]efficiency.Cost    // by "namespace/pod"; nil: no cost source
	idleGPU efficiency.Sample

	accelerators []platformv1beta1.InventoryAccelerator // what the cluster has, and how it shares them

	reports    map[client.ObjectKey]*platformv1beta1.EfficiencyReport // as the last cycle left them
	reportKey  func(owner client.Object) (client.ObjectKey, error)
	candidates map[client.ObjectKey][]platformv1beta1.EfficiencyCandidate // held this cycle
}

// targetResult is one target's judgement.
type targetResult struct {
	owner    client.Object
	findings []platformv1beta1.EfficiencyFinding
	reason   string // why it could not be judged, empty when it could
	cost     efficiency.Cost
	perToken *resource.Quantity // USD per million tokens, of a pool
}

// sourceError is a configured source that did not answer. A collector that asks one itself returns
// it together with a result for every target.
type sourceError struct {
	source string
	err    error
}

func (e *sourceError) Error() string { return "asking " + e.source + ": " + e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

// NeedLeaderElection keeps one replica writing the reports.
func (e *EfficiencyEvaluator) NeedLeaderElection() bool { return true }

// Start evaluates at once and then every Settings.Interval, until ctx is done.
func (e *EfficiencyEvaluator) Start(ctx context.Context) error {
	ticker := time.NewTicker(e.Settings.Interval)
	defer ticker.Stop()
	for {
		if err := e.EvaluateOnce(ctx); err != nil && ctx.Err() == nil {
			logf.FromContext(ctx).Error(err, "Could not bring every EfficiencyReport up to date")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// EvaluateOnce judges every target and brings its report up to date. While a source does not answer,
// the reports keep their findings and say so.
func (e *EfficiencyEvaluator) EvaluateOnce(ctx context.Context) error {
	start := time.Now()
	defer func() { metricEfficiencyCycle.Observe(time.Since(start).Seconds()) }()

	s, failed, err := e.snapshot(ctx)
	if err != nil {
		return err
	}
	var results []targetResult
	for _, collect := range []func(context.Context, *evalSnapshot) ([]targetResult, error){
		e.collectPools, e.collectAgents, e.collectServices, e.collectCluster, e.collectFleet,
	} {
		found, err := collect(ctx, s)
		if source := (*sourceError)(nil); errors.As(err, &source) {
			failed = source
		} else if err != nil {
			return err
		}
		results = append(results, found...)
	}

	var errs []error
	if failed != nil {
		errs = append(errs, failed)
	}
	reports := make([]platformv1beta1.EfficiencyReport, 0, len(results))
	open := map[platformv1beta1.EfficiencyFindingType]int{}
	for i := range results {
		report, err := e.write(ctx, s, &results[i], failed)
		if err == nil && failed == nil {
			err = e.apply(ctx, s, &results[i])
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("reporting on %s/%s: %w", results[i].owner.GetNamespace(), results[i].owner.GetName(), err))
		}
		if report == nil {
			continue
		}
		reports = append(reports, *report)
		for _, f := range report.Status.Findings {
			open[f.Type]++
		}
	}
	metricEfficiencyFindings.Reset()
	for kind, n := range open {
		metricEfficiencyFindings.WithLabelValues(string(kind)).Set(float64(n))
	}
	if e.Mirror != nil {
		if err := e.Mirror(ctx, reports); err != nil {
			logf.FromContext(ctx).Error(err, "Could not mirror EfficiencyReports")
		}
	}
	return errors.Join(errs...)
}

// snapshot reads the pods, the reports and every configured source. The sourceError is the first
// source that did not answer; the rest are then not asked, as nothing will be judged.
func (e *EfficiencyEvaluator) snapshot(ctx context.Context) (*evalSnapshot, *sourceError, error) {
	s := &evalSnapshot{
		now:              time.Now(),
		standaloneToZero: e.StandaloneToZero,
		windows:          efficiency.Windows{Idle: e.Settings.IdleWindow, Sizing: e.Settings.SizingWindow, Headroom: efficiencyHeadroom},
		util:             map[string]map[string]float64{},
		reports:          map[client.ObjectKey]*platformv1beta1.EfficiencyReport{},
		reportKey:        e.reportKey,
		candidates:       map[client.ObjectKey][]platformv1beta1.EfficiencyCandidate{},
	}
	if e.Now != nil {
		s.now = e.Now()
	}
	var pods corev1.PodList
	if err := e.Reader.List(ctx, &pods, client.HasLabels{platformv1beta1.LabelModelPool}); err != nil {
		return nil, nil, fmt.Errorf("listing the pools' Pods: %w", err)
	}
	s.pods = pods.Items
	var reports platformv1beta1.EfficiencyReportList
	if err := e.Client.List(ctx, &reports); err != nil {
		return nil, nil, fmt.Errorf("listing EfficiencyReports: %w", err)
	}
	for i := range reports.Items {
		s.reports[client.ObjectKeyFromObject(&reports.Items[i])] = &reports.Items[i]
	}

	if u := e.Utilization; u != nil {
		for _, q := range []struct {
			signal string
			ask    func(context.Context, time.Duration) (map[string]float64, error)
			window time.Duration
		}{
			{signalRequests, u.Requests, s.windows.Idle},
			{signalGPUUtil, u.GPUUtil, s.windows.Idle},
			{signalPromptTokens, u.PromptTokens, s.windows.Idle},
			{signalOutputTokens, u.OutputTokens, s.windows.Idle},
			{signalClaimPeak, u.ClaimPeak, s.windows.Sizing},
			{signalColdShare, u.ColdShare, s.windows.Sizing},
			{signalPeakConcurrent, u.PeakConcurrent, s.windows.Sizing},
			{signalWaitingFraction, u.WaitingFraction, s.windows.Sizing},
			{signalGPUMemPeak, u.GPUMemPeakFraction, s.windows.Sizing},
			{signalCPUP95, u.CPUP95, s.windows.Sizing},
			{signalMemPeak, u.MemPeak, s.windows.Sizing},
			// Prometheus looks at whole minutes, so what it saw for the window can fall short of it.
			{signalSeen, u.Seen, s.windows.Sizing + 2*time.Minute},
		} {
			values, err := askSource(ctx, q.ask, q.window)
			if err != nil {
				return s, &sourceError{"Prometheus", err}, nil
			}
			s.util[q.signal] = values
		}
	}
	if e.Costs != nil {
		var err error
		if s.costs, err = askSource(ctx, e.Costs.PodCosts, s.windows.Idle); err == nil {
			s.idleGPU, err = askSource(ctx, e.Costs.IdleGPUCost, s.windows.Idle)
		}
		if err != nil {
			return s, &sourceError{string(e.costSource()), err}, nil
		}
	}
	return s, nil, nil
}

func askSource[T any](ctx context.Context, ask func(context.Context, time.Duration) (T, error), window time.Duration) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, efficiencySourceTimeout)
	defer cancel()
	return ask(ctx, window)
}

func (e *EfficiencyEvaluator) costSource() platformv1beta1.EfficiencyCostSource {
	switch e.Settings.CostProvider {
	case "opencost":
		return platformv1beta1.CostSourceOpenCost
	case "kubecost":
		return platformv1beta1.CostSourceKubecost
	}
	return platformv1beta1.CostSourceNone
}

// reportKey is where the report about owner lives.
func (e *EfficiencyEvaluator) reportKey(owner client.Object) (client.ObjectKey, error) {
	gvk, err := apiutil.GVKForObject(owner, e.Client.Scheme())
	if err != nil {
		return client.ObjectKey{}, err
	}
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: strings.ToLower(gvk.Kind) + "-" + owner.GetName()}
	if key.Namespace == "" {
		key.Namespace = e.Namespace
	}
	return key, nil
}

// write brings the report about r.owner up to date and returns it: nil when the owner opted out, or
// when a member cluster wrote the report, which is then not this cluster's to change.
func (e *EfficiencyEvaluator) write(ctx context.Context, s *evalSnapshot, r *targetResult, failed *sourceError) (*platformv1beta1.EfficiencyReport, error) {
	key, err := e.reportKey(r.owner)
	if err != nil {
		return nil, err
	}
	stored := s.reports[key]
	if stored != nil && stored.Spec.Cluster != "" {
		return nil, nil
	}
	if r.owner.GetAnnotations()[platformv1beta1.AnnotationEfficiency] == "ignore" {
		if stored == nil {
			return nil, nil
		}
		return nil, client.IgnoreNotFound(e.Client.Delete(ctx, stored))
	}
	report, err := e.ensureReport(ctx, key, stored, r.owner)
	if err != nil {
		return stored, err
	}

	before := report.Status.DeepCopy()
	if failed != nil {
		setCondition(&report.Status.Conditions, report.Generation, platformv1beta1.ConditionEvaluated, metav1.ConditionFalse,
			platformv1beta1.ReasonSourceUnavailable, failed.source+" did not answer. The findings are from the last time it did.")
	} else {
		e.judge(s, key, r, report)
	}
	if equality.Semantic.DeepEqual(before, &report.Status) {
		return report, nil
	}
	if err := e.Client.Status().Update(ctx, report); err != nil {
		return stored, fmt.Errorf("updating EfficiencyReport status: %w", err)
	}
	for _, f := range report.Status.Findings {
		if !slices.ContainsFunc(before.Findings, func(old platformv1beta1.EfficiencyFinding) bool { return old.Type == f.Type }) {
			e.Recorder.Event(r.owner, corev1.EventTypeNormal, EventReasonEfficiencyFinding, f.Summary)
			before.Findings = append(before.Findings, f) // one Event per type
		}
	}
	return report, nil
}

// ensureReport creates the report at key, or restores the identity of the stored one.
func (e *EfficiencyEvaluator) ensureReport(ctx context.Context, key client.ObjectKey, stored *platformv1beta1.EfficiencyReport,
	owner client.Object) (*platformv1beta1.EfficiencyReport, error) {
	gvk, err := apiutil.GVKForObject(owner, e.Client.Scheme())
	if err != nil {
		return nil, err
	}
	tenant, err := e.tenantOf(ctx, owner)
	if err != nil {
		return nil, err
	}
	report := &platformv1beta1.EfficiencyReport{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	if stored != nil {
		report = stored.DeepCopy()
	}
	report.Spec.TargetRef = platformv1beta1.EfficiencyTargetRef{Kind: gvk.Kind, Namespace: owner.GetNamespace(), Name: owner.GetName()}
	if report.Labels == nil {
		report.Labels = map[string]string{}
	}
	report.Labels[platformv1beta1.LabelOwnerKind] = gvk.Kind
	report.Labels[platformv1beta1.LabelOwnerName] = owner.GetName()
	delete(report.Labels, platformv1beta1.LabelTenant)
	if tenant != "" {
		report.Labels[platformv1beta1.LabelTenant] = tenant
	}
	if err := controllerutil.SetOwnerReference(owner, report, e.Client.Scheme()); err != nil {
		return nil, err
	}
	switch {
	case stored == nil:
		err = e.Client.Create(ctx, report)
	case !equality.Semantic.DeepEqual(stored, report):
		err = e.Client.Update(ctx, report)
	}
	if err != nil {
		return nil, fmt.Errorf("writing EfficiencyReport: %w", err)
	}
	return report, nil
}

// tenantOf is the tenant owner names, or the one its namespace belongs to.
func (e *EfficiencyEvaluator) tenantOf(ctx context.Context, owner client.Object) (string, error) {
	tenant := ""
	switch o := owner.(type) {
	case *platformv1beta1.ManagedAgent:
		tenant = o.Spec.TenantRef
	case *platformv1beta1.SandboxService:
		tenant = o.Spec.TenantRef
	}
	if tenant != "" || owner.GetNamespace() == "" {
		return tenant, nil
	}
	var ns corev1.Namespace
	if err := e.Client.Get(ctx, client.ObjectKey{Name: owner.GetNamespace()}, &ns); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return ns.Labels[platformv1beta1.LabelTenant], nil
}

// judge writes r into report's status.
func (e *EfficiencyEvaluator) judge(s *evalSnapshot, key client.ObjectKey, r *targetResult, report *platformv1beta1.EfficiencyReport) {
	known := report.Status.Findings
	findings := slices.Clone(r.findings)
	slices.SortStableFunc(findings, func(a, b platformv1beta1.EfficiencyFinding) int { return cmp.Compare(savings(b), savings(a)) })
	findings = findings[:min(len(findings), maxEfficiencyFindings)]

	st := platformv1beta1.EfficiencyReportStatus{CostSource: e.costSource(), Findings: findings, Candidates: s.candidates[key],
		CostPerMillionTokens: r.perToken, Conditions: report.Status.Conditions}
	if r.cost.Total.Known {
		cost := efficiency.Monthly(r.cost.Total.Value)
		st.MonthlyCost = &cost
	}
	for i := range findings {
		f := &findings[i]
		if f.FirstObserved.IsZero() {
			f.FirstObserved = metav1.NewTime(s.now).Rfc3339Copy()
			if j := slices.IndexFunc(known, func(old platformv1beta1.EfficiencyFinding) bool { return old.Type == f.Type }); j >= 0 {
				f.FirstObserved = known[j].FirstObserved
			}
		}
		if f.MonthlySavings != nil {
			if st.MonthlySavings == nil {
				st.MonthlySavings = resource.NewQuantity(0, resource.DecimalSI)
			}
			st.MonthlySavings.Add(*f.MonthlySavings)
		}
	}
	status, reason := metav1.ConditionTrue, platformv1beta1.ConditionEvaluated
	if r.reason != "" {
		status, reason = metav1.ConditionFalse, r.reason
	}
	setCondition(&st.Conditions, report.Generation, platformv1beta1.ConditionEvaluated, status, reason, efficiencyMessages[r.reason])
	report.Status = st
}

// savings orders findings: one with no known saving comes after those that have one.
func savings(f platformv1beta1.EfficiencyFinding) float64 {
	if f.MonthlySavings == nil {
		return -1
	}
	return f.MonthlySavings.AsApproximateFloat64()
}

// podsOf is pool's pods that have not finished.
func (s *evalSnapshot) podsOf(pool client.Object) []corev1.Pod {
	var out []corev1.Pod
	for _, p := range s.pods {
		if p.Namespace == pool.GetNamespace() && p.Labels[platformv1beta1.LabelModelPool] == pool.GetName() && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			out = append(out, p)
		}
	}
	return out
}

// sample is agg over the pods signal was measured for, unknown when it was measured for none.
func (s *evalSnapshot) sample(signal string, pods []corev1.Pod, agg func([]float64) float64) efficiency.Sample {
	var values []float64
	for i := range pods {
		if v, ok := s.util[signal][client.ObjectKeyFromObject(&pods[i]).String()]; ok {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return efficiency.Sample{}
	}
	return efficiency.Known(agg(values))
}

// costOf is what pods cost together, by the hour.
func (s *evalSnapshot) costOf(pods []corev1.Pod) efficiency.Cost {
	var sum efficiency.Cost
	for i := range pods {
		c := s.costs[client.ObjectKeyFromObject(&pods[i]).String()]
		for _, part := range []struct{ sum, pod *efficiency.Sample }{{&sum.CPU, &c.CPU}, {&sum.RAM, &c.RAM}, {&sum.GPU, &c.GPU}, {&sum.Total, &c.Total}} {
			if part.pod.Known {
				*part.sum = efficiency.Known(part.sum.Value + part.pod.Value)
			}
		}
	}
	return sum
}

// heldSince is since when a state that becomes a finding if it lasts has held. Ask only while it
// holds: a cycle that does not ask restarts the clock.
func (s *evalSnapshot) heldSince(owner client.Object, findingType, key string) time.Time {
	at, err := s.reportKey(owner)
	if err != nil {
		return s.now // the report cannot be written either, and that fails with this error
	}
	c := platformv1beta1.EfficiencyCandidate{Type: platformv1beta1.EfficiencyFindingType(findingType), Key: key, Since: metav1.NewTime(s.now).Rfc3339Copy()}
	if stored := s.reports[at]; stored != nil {
		for _, old := range stored.Status.Candidates {
			if old.Type == c.Type && old.Key == c.Key {
				c.Since = old.Since
			}
		}
	}
	s.candidates[at] = append(s.candidates[at], c)
	return c.Since.Time
}
