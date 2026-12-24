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
	"encoding/json"
	"maps"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

func TestUndoOf(t *testing.T) {
	object := `{"spec":{"a":1,"b":{"c":"x","d":true},"list":[1,2]},"status":{}}`
	for patch, want := range map[string]string{
		`{"spec":{"a":2}}`:                           `{"spec":{"a":1}}`,
		`{"spec":{"a":2,"new":3,"b":{"c":"y"}}}`:     `{"spec":{"a":1,"new":null,"b":{"c":"x"}}}`,
		`{"spec":{"made":{"deep":{"er":1}}}}`:        `{"spec":{"made":null}}`,
		`{"spec":{"b":null,"list":[3]}}`:             `{"spec":{"b":{"c":"x","d":true},"list":[1,2]}}`,
		`{"spec":{"a":{"was":"a number, not map"}}}`: `{"spec":{"a":1}}`,
	} {
		var p, o, w map[string]any
		for raw, into := range map[string]*map[string]any{patch: &p, object: &o, want: &w} {
			if err := json.Unmarshal([]byte(raw), into); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := json.Marshal(undoOf(p, o))
		if exp, _ := json.Marshal(w); string(got) != string(exp) {
			t.Errorf("undo of %s = %s, want %s", patch, got, exp)
		}
	}
}

var _ = Describe("EfficiencyEvaluator applying what it found", func() {
	var (
		t        *collectorSpec
		recorder *record.FakeRecorder
	)
	BeforeEach(func(ctx SpecContext) {
		t = newCollectorSpec(ctx)
		t.Usage = &fakeEfficiencyUsage{}
		recorder = record.NewFakeRecorder(100)
		t.Recorder, t.Settings.Apply = recorder, true
	})
	// idleAgent keeps a warm sandbox nobody claimed in the sizing window.
	idleAgent := func(ctx context.Context, name string, annotations, labels map[string]string) *platformv1beta1.ManagedAgent {
		GinkgoHelper()
		ma := t.readyAgent(ctx, name, platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 2},
			func(ma *platformv1beta1.ManagedAgent) { ma.Annotations, ma.Labels = annotations, labels })
		return ma
	}
	get := func(ctx context.Context, ma *platformv1beta1.ManagedAgent) *platformv1beta1.ManagedAgent {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		return ma
	}
	events := func() (got []string) {
		for len(recorder.Events) > 0 {
			got = append(got, <-recorder.Events)
		}
		return got
	}
	apply := map[string]string{platformv1beta1.AnnotationEfficiency: platformv1beta1.EfficiencyApply}

	It("applies a finding once, says so, and leaves what a person then sets", func(ctx SpecContext) {
		ma := idleAgent(ctx, "idle", maps.Clone(apply), nil)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, ma).Spec.Sandbox.WarmReplicas).To(BeZero())
		Expect(t.report(ctx, "managedagent-idle").Status.Findings).To(ConsistOf(HaveField("Type", platformv1beta1.FindingIdleWarmPool)), "the report says why")
		Expect(events()).To(ContainElement(And(ContainSubstring(EventReasonEfficiencyApplied), ContainSubstring("IdleWarmPool"))))
		var applied map[string]appliedFinding
		Expect(json.Unmarshal([]byte(ma.Annotations[platformv1beta1.AnnotationEfficiencyApplied]), &applied)).To(Succeed())
		Expect(applied).To(HaveKeyWithValue("IdleWarmPool", HaveField("Time.UTC()", t.now.UTC())))

		By("undoing it with the patch it left")
		undo := applied["IdleWarmPool"].Undo
		Expect(k8sClient.Patch(ctx, ma, client.RawPatch(types.MergePatchType, undo))).To(Succeed())
		Expect(ma.Spec.Sandbox.WarmReplicas).To(Equal(int32(2)))
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, ma).Spec.Sandbox.WarmReplicas).To(Equal(int32(2)), "a person's choice stands")

		By("applying it again once its record is gone")
		delete(ma.Annotations, platformv1beta1.AnnotationEfficiencyApplied)
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, ma).Spec.Sandbox.WarmReplicas).To(BeZero())
	})

	It("changes nothing it was not asked to", func(ctx SpecContext) {
		quiet := idleAgent(ctx, "quiet", nil, nil)
		placed := idleAgent(ctx, "placed", maps.Clone(apply), map[string]string{platformv1beta1.LabelPlacedByHub: "true"})
		// Another finding with a patch: it changes what the sandboxes get, so a person applies it.
		sized := idleAgent(ctx, "sized", maps.Clone(apply), nil)
		t.sources.set(signalClaimPeak, t.ns+"/"+sandbox.WarmPoolName(sized), 1)
		t.Usage = &fakeEfficiencyUsage{active: 1}
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-sized").Status.Findings).To(ConsistOf(HaveField("Type", platformv1beta1.FindingOversizedWarmPool)))
		t.Usage = &fakeEfficiencyUsage{}
		t.sources.utilErr = context.DeadlineExceeded
		stale := idleAgent(ctx, "stale", maps.Clone(apply), nil)
		Expect(t.EvaluateOnce(ctx)).NotTo(Succeed())
		Expect(get(ctx, stale).Spec.Sandbox.WarmReplicas).To(Equal(int32(2)), "nothing was judged")
		t.sources.utilErr = nil
		t.Settings.Apply = false
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		for _, ma := range []*platformv1beta1.ManagedAgent{quiet, placed, sized, stale} {
			Expect(get(ctx, ma).Spec.Sandbox.WarmReplicas).To(Equal(int32(2)), ma.Name)
			Expect(ma.Annotations).NotTo(HaveKey(platformv1beta1.AnnotationEfficiencyApplied))
		}
		t.Settings.Apply = true
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, placed).Spec.Sandbox.WarmReplicas).To(Equal(int32(2)), "the hub would put its own back")
		Expect(get(ctx, quiet).Spec.Sandbox.WarmReplicas).To(Equal(int32(2)))
		Expect(get(ctx, stale).Spec.Sandbox.WarmReplicas).To(BeZero())
	})
})
