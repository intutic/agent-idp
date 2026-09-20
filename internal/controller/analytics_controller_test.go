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

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
	"github.com/ishangupta-ds/agent-idp/pkg/metering"
)

// fakeAnalyticsStore serves a steady baseline of 2 calls/300 tokens a minute, plus whatever
// per-minute overrides a test sets, and records anomalies like the real store (idempotently).
type fakeAnalyticsStore struct {
	override  map[time.Time]metering.Bucket
	anomalies map[string]metering.Anomaly
	queried   []string
}

func (f *fakeAnalyticsStore) Buckets(_ context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.Bucket, error) {
	f.queried = append(f.queried, agent)
	var out []metering.Bucket
	for t := from; t.Before(to); t = t.Add(width) {
		b := metering.Bucket{Start: t, Calls: 2, Tokens: 300}
		if o, ok := f.override[t]; ok {
			b = o
		}
		out = append(out, b)
	}
	return out, nil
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
	newAgent := func(ns string, placement *platformv1alpha1.PlacementSpec) *platformv1alpha1.ManagedAgent {
		ma := &platformv1alpha1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "busy", Namespace: ns},
			Spec: platformv1alpha1.ManagedAgentSpec{
				Harness:   platformv1alpha1.HarnessSpec{Type: platformv1alpha1.HarnessTypeDeclarative},
				Model:     platformv1alpha1.ModelSpec{Backend: platformv1alpha1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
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

	It("does nothing when the agent's TelemetryPolicy disables analytics", func() {
		ns := newNamespace()
		Expect(k8sClient.Create(ctx, &platformv1alpha1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "quiet", Namespace: ns},
			Spec: platformv1alpha1.TelemetryPolicySpec{Default: true,
				Analytics: platformv1alpha1.TelemetryAnalyticsSpec{Enabled: ptr.To(false)}},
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
		ma := newAgent(ns, &platformv1alpha1.PlacementSpec{ClusterSet: "agentidp-fleet"})
		store := &fakeAnalyticsStore{anomalies: map[string]metering.Anomaly{}}
		r := &AnalyticsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Store: store,
			Recorder: record.NewFakeRecorder(10), Now: func() time.Time { return now }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ma.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.queried).To(BeEmpty())
	})
})
