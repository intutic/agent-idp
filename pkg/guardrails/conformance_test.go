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

// Registry conformance tests (M14): every real GuardrailProvider implementation must
// satisfy the same basic contract regardless of which one a GuardrailPolicy names — this
// file runs one shared assertion table against all three (intutic, presidio, nemo) rather
// than duplicating the same checks in each provider's own package.
package guardrails_test

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/guardrails/nemoshim"
	"github.com/intutic/agent-idp/pkg/guardrails/presidio"
	"k8s.io/utils/ptr"
)

// conformanceProviders lists every real (non-test-double) Provider implementation this
// build ships, independent of whether cmd/main.go actually registers it at startup (that
// registration is env-gated — see cmd/main.go's doc — but every provider must still be
// individually conformant).
func conformanceProviders() map[string]guardrails.Provider {
	return map[string]guardrails.Provider{
		intuticshim.ProviderName: &intuticshim.Intutic{},
		presidio.ProviderName:    &presidio.Presidio{},
		nemoshim.ProviderName:    &nemoshim.NemoShim{},
	}
}

func TestConformance_NameMatchesRegistryKey(t *testing.T) {
	for name, p := range conformanceProviders() {
		if got := p.Name(); got != name {
			t.Errorf("provider registered as %q reports Name() = %q, want it to match", name, got)
		}
	}
}

func TestConformance_MapPolicyNeverErrorsOnEmptyPolicy(t *testing.T) {
	for name, p := range conformanceProviders() {
		if _, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{}); err != nil {
			t.Errorf("%s.MapPolicy(empty policy) errored: %v — MapPolicy's contract is translation, it must apply defaults, not reject an empty spec", name, err)
		}
	}
}

func TestConformance_MapPolicyRaw(t *testing.T) {
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), PII: true, Action: "redact"},
		},
	}
	for name, p := range conformanceProviders() {
		cfg, err := p.MapPolicy(gp)
		if err != nil {
			t.Fatalf("%s.MapPolicy: %v", name, err)
		}
		if len(cfg.Raw) == 0 {
			t.Errorf("%s.MapPolicy returned an empty Raw payload for a non-empty policy", name)
		}
	}
}

func TestConformance_EvaluateNeverPanics(t *testing.T) {
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP:             platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true)},
			PromptInjection: platformv1alpha1.GuardrailPromptInjectionSpec{Enabled: true},
		},
	}
	for name, p := range conformanceProviders() {
		t.Run(name, func(t *testing.T) {
			cfg, err := p.MapPolicy(gp)
			if err != nil {
				t.Fatalf("MapPolicy: %v", err)
			}
			// A provider with a network dependency (presidio) is expected to ERROR here
			// (nothing is listening at an empty AnalyzerURL/AnonymizerURL) — the
			// conformance bar is "doesn't panic and returns a real error", not "always
			// succeeds without a backing service configured".
			v, err := p.Evaluate(context.Background(), guardrails.DirectionRequest, []byte("benign text"), cfg)
			if err == nil && v.Action == "" {
				t.Error("Evaluate returned neither an error nor a populated Action")
			}
		})
	}
}

func TestConformance_HealthReturnsAValidStatus(t *testing.T) {
	valid := map[metav1.ConditionStatus]bool{metav1.ConditionTrue: true, metav1.ConditionFalse: true, metav1.ConditionUnknown: true}
	for name, p := range conformanceProviders() {
		if got := p.Health(); !valid[got] {
			t.Errorf("%s.Health() = %q, want one of True/False/Unknown", name, got)
		}
	}
}

func TestConformance_ProgramEgressDoesNotPanicOnNilManagedAgent(t *testing.T) {
	// Every current provider documents ProgramEgress as a no-op (see each package's doc) —
	// this pins that contract so a future implementation can't silently start requiring a
	// non-nil ManagedAgent without a deliberate, reviewed doc change.
	for name, p := range conformanceProviders() {
		if err := p.ProgramEgress(context.Background(), nil); err != nil {
			t.Errorf("%s.ProgramEgress(nil) = %v, want nil (documented no-op)", name, err)
		}
	}
}
