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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/analytics"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// fakeAnalyticsStore serves a steady baseline of 2 calls/300 tokens a minute, plus whatever
// per-minute overrides a test sets, and records anomalies like the real store (idempotently).
type fakeAnalyticsStore struct {
	override  map[time.Time]metering.Bucket
	anomalies map[string]metering.Anomaly
	queried   []string
	// vary gives each minute a deterministic wobble (1-4 calls, ±20% per-call sizes, split
	// 200 in / 100 out per call) — a multivariate model cannot learn a week that never moves.
	vary bool
	// idleBefore makes every minute before it idle (a young agent).
	idleBefore time.Time
}

func (f *fakeAnalyticsStore) Buckets(_ context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.Bucket, error) {
	f.queried = append(f.queried, agent)
	var out []metering.Bucket
	perBucket := float64(width / time.Minute) // 2 calls/300 tokens a minute, whatever the width
	for t := from; t.Before(to); t = t.Add(width) {
		b := metering.Bucket{Start: t, Calls: int64(2 * perBucket), Tokens: 300 * perBucket, TokensIn: 200 * perBucket, TokensOut: 100 * perBucket}
		if f.vary && width == time.Minute {
			i := t.Unix() / 60
			calls := float64(1 + i%4)
			size := 1 + 0.2*float64(i%7-3)/3
			b = metering.Bucket{Start: t, Calls: int64(calls), TokensIn: calls * 200 * size, TokensOut: calls * 100 * (2 - size)}
			b.Tokens = b.TokensIn + b.TokensOut
		}
		for at, o := range f.override { // by instant: t is in the reconciler's zone
			if at.Equal(t) {
				b = o
			}
		}
		if t.Before(f.idleBefore) {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeAnalyticsStore) BlockBuckets(context.Context, string, time.Time, time.Time, time.Duration) ([]metering.BlockBucket, error) {
	return nil, nil
}

func (f *fakeAnalyticsStore) RecordAnomaly(_ context.Context, a metering.Anomaly) (bool, error) {
	key := fmt.Sprintf("%s/%s/%s", a.Agent, a.Metric, a.BucketStart)
	if _, ok := f.anomalies[key]; ok {
		return false, nil
	}
	f.anomalies[key] = a
	return true, nil
}

var _ = Describe("AnalyticsReconciler", func() {
	now := time.Date(2026, 9, 18, 12, 30, 20, 0, time.UTC)
	lastComplete := now.Truncate(time.Minute).Add(-time.Minute)

	newNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "analytics-" + randSuffix()}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	newAgent := func(ns string, placement *platformv1beta1.PlacementSpec) *platformv1beta1.ManagedAgent {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "busy", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness:   platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:     platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
				Placement: placement,
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		return ma
	}
	drain := func(rec *record.FakeRecorder) []string {
		var events []string
		for {
			select {
			case e := <-rec.Events:
				events = append(events, e)
			default:
				return events
			}
		}
	}

	It("records a burst once and emits one AnomalyDetected Event, staying quiet on steady traffic", func() {
		ns := newNamespace()
		ma := newAgent(ns, nil)
		store := &fakeAnalyticsStore{override: map[time.Time]metering.Bucket{}, anomalies: map[string]metering.Anomaly{}}
		rec := record.NewFakeRecorder(10)
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: rec,
			Now: func() time.Time { return now }}
		reconcileOnce := func() {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Minute))
		}

		By("steady traffic: nothing")
		reconcileOnce()
		Expect(store.queried).To(ContainElement(litellm.KeyAlias(ns, ma.Name)))
		Expect(store.anomalies).To(BeEmpty())
		Expect(drain(rec)).To(BeEmpty())

		By("a burst in the last complete minute: calls and tokens are anomalous, one Event each")
		store.override[lastComplete] = metering.Bucket{Start: lastComplete, Calls: 40, Tokens: 6000}
		reconcileOnce()
		Expect(store.anomalies).To(HaveLen(2))
		events := drain(rec)
		Expect(events).To(HaveLen(2))
		Expect(events).To(ContainElement(And(
			HavePrefix("Warning "+EventReasonAnomalyDetected+" calls: 40.0 calls in the minute from 12:29Z"),
			ContainSubstring("sensitivity medium"),
		)))

		By("the same minute judged again on the next pass: no second Event")
		reconcileOnce()
		Expect(store.anomalies).To(HaveLen(2))
		Expect(drain(rec)).To(BeEmpty())
	})

	It("judges with the seasonal model when the policy asks for it, recording the model (row 4, M24b)", func() {
		ns := newNamespace()
		model := "seasonal"
		Expect(k8sClient.Create(ctx, &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "rhythm", Namespace: ns},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, Analytics: platformv1beta1.TelemetryAnalyticsSpec{Model: model}},
		})).To(Succeed())
		ma := newAgent(ns, nil)
		store := &fakeAnalyticsStore{override: map[time.Time]metering.Bucket{}, anomalies: map[string]metering.Anomaly{}}
		rec := record.NewFakeRecorder(10)
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: rec,
			Now: func() time.Time { return now }}

		By("steady traffic against a steady week: nothing")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.anomalies).To(BeEmpty())
		Expect(drain(rec)).To(BeEmpty())

		By("a burst: recorded and reported as judged by the seasonal model")
		store.override[lastComplete] = metering.Bucket{Start: lastComplete, Calls: 40, Tokens: 6000}
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.anomalies).To(HaveLen(2))
		for _, a := range store.anomalies {
			Expect(a.Model).To(Equal(model))
			Expect(a.Baseline).To(BeNumerically(">", 0))
		}
		Expect(drain(rec)).To(ContainElement(ContainSubstring("model seasonal)")))
	})

	It("fits a minute judged after the hour turns against the hours before its own, not its own hour (M24b)", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "rhythm", Namespace: ns},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, Analytics: platformv1beta1.TelemetryAnalyticsSpec{Model: "seasonal"}},
		})).To(Succeed())
		ma := newAgent(ns, nil)
		// Twenty seconds into 13:00, the pass still re-judges 12:59. 12:00's hour is fifty calls a
		// minute: a fit that included it would expect far more than the steady two at 12:00.
		afterHour := time.Date(2026, 9, 18, 13, 0, 20, 0, time.UTC)
		lastOfHour := afterHour.Truncate(time.Hour).Add(-time.Minute)
		ownHour := lastOfHour.Truncate(time.Hour)
		store := &fakeAnalyticsStore{anomalies: map[string]metering.Anomaly{}, override: map[time.Time]metering.Bucket{
			ownHour:    {Start: ownHour, Calls: 50 * 60, Tokens: 300 * 60},
			lastOfHour: {Start: lastOfHour, Calls: 40, Tokens: 6000},
		}}
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: record.NewFakeRecorder(10),
			Now: func() time.Time { return afterHour }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		a, ok := store.anomalies[fmt.Sprintf("%s/calls/%s", litellm.KeyAlias(ns, ma.Name), lastOfHour)]
		Expect(ok).To(BeTrue(), "12:59's burst should be recorded: %v", store.anomalies)
		Expect(a.Model).To(Equal("seasonal"))
		Expect(a.Baseline).To(BeNumerically("~", 2, 0.5), "the baseline is the steady week's two a minute")
	})

	It("judges a minute's shape with an isolation forest fitted to the agent's week, explaining the verdict", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "shape", Namespace: ns},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, Analytics: platformv1beta1.TelemetryAnalyticsSpec{Model: "iforest"}},
		})).To(Succeed())
		ma := newAgent(ns, nil)
		store := &fakeAnalyticsStore{override: map[time.Time]metering.Bucket{}, anomalies: map[string]metering.Anomaly{}, vary: true}
		rec := record.NewFakeRecorder(10)
		// The operator's clock is not UTC (its pod's Local), while the store's minutes are:
		// found live, a minute keyed by time.Time never matched across the two.
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: rec,
			Now: func() time.Time { return now.In(time.FixedZone("CET", 3600)) }}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}}

		By("an ordinary week: nothing")
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.anomalies).To(BeEmpty())
		Expect(drain(rec)).To(BeEmpty())

		By("replies five times their usual length at the usual call rate: one anomaly, attributed to reply size")
		store.override[lastComplete] = metering.Bucket{Start: lastComplete, Calls: 2, TokensIn: 400, TokensOut: 1000, Tokens: 1400}
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.anomalies).To(HaveLen(1))
		for _, a := range store.anomalies {
			Expect(a.Model).To(Equal("iforest"))
			Expect(a.Metric).To(Equal("tokens_out_per_call"))
			Expect(a.Value).To(Equal(500.0))
			Expect(a.Baseline).To(BeNumerically("~", 100, 20))
			Expect(a.Attribution["tokens_out_per_call"]).To(BeNumerically(">", 0.5))
		}
		Expect(drain(rec)).To(ConsistOf(And(
			ContainSubstring("unlike the agent's last week"),
			ContainSubstring("model iforest"),
			ContainSubstring("tokens_out_per_call was 500 tokens against a median of 100 tokens"),
		)))

		By("per-metric, the same minute is ordinary: ewma sees nothing")
		ewma := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: rec, Now: func() time.Time { return now }}
		found, err := ewma.detect(ctx, litellm.KeyAlias(ns, ma.Name), analytics.New(analytics.ModelEWMA), analytics.ConfigFor("medium"))
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeEmpty())
	})

	It("judges a young agent by ewma until it has enough history, and says so", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "young", Namespace: ns},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, Analytics: platformv1beta1.TelemetryAnalyticsSpec{Model: "autoencoder"}},
		})).To(Succeed())
		ma := newAgent(ns, nil)
		store := &fakeAnalyticsStore{override: map[time.Time]metering.Bucket{}, anomalies: map[string]metering.Anomaly{},
			idleBefore: now.Add(-90 * time.Minute)}
		store.override[lastComplete] = metering.Bucket{Start: lastComplete, Calls: 40, Tokens: 6000, TokensIn: 4000, TokensOut: 2000}
		rec := record.NewFakeRecorder(10)
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store, Recorder: rec,
			Now: func() time.Time { return now }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.anomalies).To(HaveLen(2))
		for _, a := range store.anomalies {
			Expect(a.Model).To(Equal("ewma"))
		}
		Expect(drain(rec)).To(ContainElement(MatchRegexp(`autoencoder needs 240 active minutes of history, has \d+; judged by ewma`)))
	})

	It("does nothing when the agent's TelemetryPolicy disables analytics", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "quiet", Namespace: ns},
			Spec: platformv1beta1.TelemetryPolicySpec{Default: true,
				Analytics: platformv1beta1.TelemetryAnalyticsSpec{Enabled: ptr.To(false)}},
		})).To(Succeed())
		ma := newAgent(ns, nil)
		store := &fakeAnalyticsStore{override: map[time.Time]metering.Bucket{
			lastComplete: {Start: lastComplete, Calls: 40, Tokens: 6000},
		}, anomalies: map[string]metering.Anomaly{}}
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store,
			Recorder: record.NewFakeRecorder(10), Now: func() time.Time { return now }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.queried).To(BeEmpty())
	})

	It("skips placed agents, which run and are judged on their fleet clusters", func() {
		ns := newNamespace()
		ma := newAgent(ns, &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet"})
		store := &fakeAnalyticsStore{anomalies: map[string]metering.Anomaly{}}
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store,
			Recorder: record.NewFakeRecorder(10), Now: func() time.Time { return now }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.queried).To(BeEmpty())
	})
})
