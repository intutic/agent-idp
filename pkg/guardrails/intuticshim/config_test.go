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
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func TestConfig_MarshalUnmarshalRoundTrip(t *testing.T) {
	var cfg Config
	cfg.KillSwitch = true
	cfg.DLP.Secrets = true
	cfg.DLP.Action = DLPActionBlock
	cfg.LoopBurn.MaxCallsPerMin = 30
	cfg.LoopBurn.MaxUSDPerRun = 12.5
	cfg.LoopBurn.Action = BreakerActionKill

	b, err := cfg.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	got, err := UnmarshalConfig(b)
	if err != nil {
		t.Fatalf("UnmarshalConfig: %v", err)
	}
	if got != cfg {
		t.Errorf("round trip = %+v, want %+v", got, cfg)
	}
}

func TestMapPolicy_AppliesDefaults(t *testing.T) {
	gp := platformv1alpha1.GuardrailPolicy{}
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
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: true, Action: string(DLPActionBlock)},
			LoopBurn: platformv1alpha1.GuardrailLoopBurnSpec{
				MaxToolCallsPerMin: 42, MaxUSDPerRun: &budget, Action: string(BreakerActionBlock),
			},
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
}
