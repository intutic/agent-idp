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

package intuticshim

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"k8s.io/utils/ptr"
)

func TestConfig_MarshalUnmarshalRoundTrip(t *testing.T) {
	var cfg Config
	cfg.KillSwitch = true
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionBlock
	cfg.LoopBurn.MaxCallsPerMin = 30
	cfg.LoopBurn.MaxUSDPerRun = 12.5
	cfg.LoopBurn.Action = BreakerActionKill
	cfg.CircuitBreaker.ErrorRatePercent = 50
	cfg.CircuitBreaker.WindowSeconds = 60
	cfg.CircuitBreaker.CooldownSeconds = 300
	cfg.CircuitBreaker.Action = BreakerActionBlock
	cfg.Egress.Allow = []string{"api.example.com", "*.internal"}
	cfg.Egress.DefaultPolicy = "deny"
	cfg.PromptInjection.Enabled = true
	cfg.Audit.OTel = true
	cfg.Intercept.Mode = "sidecar"
	cfg.Intercept.MTLS = true
	cfg.Mode = "inline"
	cfg.ProviderConfig = map[string]string{"key": "value"}

	b, err := cfg.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	got, err := UnmarshalConfig(b)
	if err != nil {
		t.Fatalf("UnmarshalConfig: %v", err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Errorf("round trip = %+v, want %+v", got, cfg)
	}
}

func TestMapPolicy_AppliesDefaults(t *testing.T) {
	gp := platformv1beta1.GuardrailPolicy{}
	cfg, err := MapPolicy(gp)
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	if cfg.DLP.Action != "redact" {
		t.Errorf("DLP.Action default = %q, want redact", cfg.DLP.Action)
	}
	if cfg.LoopBurn.Action != "kill" {
		t.Errorf("LoopBurn.Action default = %q, want kill", cfg.LoopBurn.Action)
	}
}

func TestMapPolicy_TranslatesEveryField(t *testing.T) {
	budget := resource.MustParse("25")
	gp := platformv1beta1.GuardrailPolicy{
		Spec: platformv1beta1.GuardrailPolicySpec{
			Mode:      "async",
			Intercept: platformv1beta1.GuardrailInterceptSpec{Mode: "sidecar", MTLS: ptr.To(true)},
			DLP:       platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: string(DLPActionBlock)},
			Egress: platformv1beta1.GuardrailEgressSpec{
				Allow: []string{"api.example.com", "*.internal"}, DefaultPolicy: "allow",
			},
			LoopBurn: platformv1beta1.GuardrailLoopBurnSpec{
				MaxToolCallsPerMin: 42, MaxUSDPerRun: &budget, Action: string(BreakerActionBlock),
			},
			CircuitBreaker: platformv1beta1.GuardrailCircuitBreakerSpec{
				ErrorRatePercent: 25, WindowSeconds: 90, CooldownSeconds: 120, Action: string(BreakerActionKill),
			},
			PromptInjection: platformv1beta1.GuardrailPromptInjectionSpec{Enabled: true},
			Audit:           platformv1beta1.GuardrailAuditSpec{OTel: ptr.To(true)},
			ProviderConfig:  map[string]string{"apiKey": "ref"},
		},
	}
	cfg, err := MapPolicy(gp)
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	if !cfg.DLP.Secrets || cfg.DLP.Action != "block" {
		t.Errorf("DLP = %+v", cfg.DLP)
	}
	if cfg.LoopBurn.MaxCallsPerMin != 42 || cfg.LoopBurn.MaxUSDPerRun != 25 || cfg.LoopBurn.Action != "block" {
		t.Errorf("LoopBurn = %+v", cfg.LoopBurn)
	}
	if cfg.CircuitBreaker.ErrorRatePercent != 25 || cfg.CircuitBreaker.WindowSeconds != 90 ||
		cfg.CircuitBreaker.CooldownSeconds != 120 || cfg.CircuitBreaker.Action != BreakerActionKill {
		t.Errorf("CircuitBreaker = %+v", cfg.CircuitBreaker)
	}
	if len(cfg.Egress.Allow) != 2 || cfg.Egress.Allow[0] != "api.example.com" || cfg.Egress.DefaultPolicy != "allow" {
		t.Errorf("Egress = %+v", cfg.Egress)
	}
	if !cfg.PromptInjection.Enabled {
		t.Errorf("PromptInjection = %+v", cfg.PromptInjection)
	}
	if !cfg.Audit.OTel {
		t.Errorf("Audit = %+v", cfg.Audit)
	}
	if cfg.Intercept.Mode != "sidecar" || !cfg.Intercept.MTLS {
		t.Errorf("Intercept = %+v", cfg.Intercept)
	}
	if cfg.Mode != "async" {
		t.Errorf("Mode = %q, want async", cfg.Mode)
	}
	if cfg.ProviderConfig["apiKey"] != "ref" {
		t.Errorf("ProviderConfig = %+v", cfg.ProviderConfig)
	}
}

func TestMapPolicy_CircuitBreakerDefaults(t *testing.T) {
	cfg, err := MapPolicy(platformv1beta1.GuardrailPolicy{})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	if cfg.CircuitBreaker.WindowSeconds != 60 {
		t.Errorf("CircuitBreaker.WindowSeconds default = %d, want 60", cfg.CircuitBreaker.WindowSeconds)
	}
	if cfg.CircuitBreaker.CooldownSeconds != 300 {
		t.Errorf("CircuitBreaker.CooldownSeconds default = %d, want 300", cfg.CircuitBreaker.CooldownSeconds)
	}
	if cfg.CircuitBreaker.Action != BreakerActionBlock {
		t.Errorf("CircuitBreaker.Action default = %q, want block", cfg.CircuitBreaker.Action)
	}
	if cfg.Egress.DefaultPolicy != "deny" {
		t.Errorf("Egress.DefaultPolicy default = %q, want deny", cfg.Egress.DefaultPolicy)
	}
	if cfg.Mode != "inline" {
		t.Errorf("Mode default = %q, want inline", cfg.Mode)
	}
	if cfg.Intercept.Mode != "sidecar" {
		t.Errorf("Intercept.Mode default = %q, want sidecar", cfg.Intercept.Mode)
	}
}

func TestMapPolicyWithDefaults_FillsBackingServicesThePolicyLeftEmpty(t *testing.T) {
	gp := platformv1beta1.GuardrailPolicy{Spec: platformv1beta1.GuardrailPolicySpec{
		DLP:             platformv1beta1.GuardrailDLPSpec{PII: true},
		PromptInjection: platformv1beta1.GuardrailPromptInjectionSpec{Enabled: true},
		ProviderConfig:  map[string]string{"presidio.analyzerUrl": "http://mine:3000"},
	}}
	cfg, err := MapPolicyWithDefaults(gp, Defaults{PresidioAnalyzerURL: "http://chart-analyzer:3000",
		PresidioAnonymizerURL: "http://chart-anonymizer:3000", NemoShimURL: "http://chart-nemo:8090"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Presidio.AnalyzerURL != "http://mine:3000" {
		t.Errorf("the policy's own providerConfig must win: %q", cfg.Presidio.AnalyzerURL)
	}
	if cfg.Presidio.AnonymizerURL != "http://chart-anonymizer:3000" || cfg.Nemo.ShimURL != "http://chart-nemo:8090" {
		t.Errorf("defaults must fill what the policy left empty: %+v %+v", cfg.Presidio, cfg.Nemo)
	}
}

func TestConfig_ApplyAgentOverrides(t *testing.T) {
	base, _ := MapPolicy(platformv1beta1.GuardrailPolicy{Spec: platformv1beta1.GuardrailPolicySpec{
		Egress: platformv1beta1.GuardrailEgressSpec{Allow: []string{"policy.example.com"}},
	}})
	ceiling := resource.MustParse("2.5")
	got := base.ApplyAgentOverrides(platformv1beta1.GuardrailSpec{
		EgressAllowlist: []string{"agent.example.com"}, CostCeilingUSD: &ceiling, MaxLoopIterations: 7,
	})
	if len(got.Egress.Allow) != 1 || got.Egress.Allow[0] != "agent.example.com" {
		t.Errorf("inline egressAllowlist must replace the policy's: %v", got.Egress.Allow)
	}
	if got.LoopBurn.MaxUSDPerRun != 2.5 || got.LoopBurn.MaxCallsPerSession != 7 {
		t.Errorf("cost ceiling / loop cap: %+v", got.LoopBurn)
	}
	untouched := base.ApplyAgentOverrides(platformv1beta1.GuardrailSpec{})
	if untouched.Egress.Allow[0] != "policy.example.com" || untouched.LoopBurn.MaxCallsPerSession != 0 {
		t.Errorf("unset inline fields keep the policy's values: %+v", untouched)
	}
}
