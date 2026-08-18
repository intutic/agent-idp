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

package presidio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails"
)

// fakePresidio stands in for real Presidio analyzer+anonymizer services, replicating just
// enough of their documented wire contract (see intuticshim/presidio.go) for these tests.
func fakePresidio(t *testing.T, hasPII bool) (analyzerURL, anonymizerURL string) {
	t.Helper()
	analyzer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !hasPII {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"entity_type":"EMAIL_ADDRESS","start":10,"end":26,"score":0.85}]`))
	}))
	t.Cleanup(analyzer.Close)

	anonymizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "my email is <REDACTED>"})
	}))
	t.Cleanup(anonymizer.Close)

	return analyzer.URL, anonymizer.URL
}

func TestPresidio_Name(t *testing.T) {
	if got := (&Presidio{}).Name(); got != "presidio" {
		t.Errorf("Name() = %q, want presidio", got)
	}
}

func TestPresidio_Evaluate_BypassesWhenPIIDisabled(t *testing.T) {
	analyzerURL, anonymizerURL := fakePresidio(t, true)
	p := &Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}

	cfg, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{PII: false}},
	})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	v, err := p.Evaluate(context.Background(), guardrails.DirectionRequest, []byte("my email is a@b.com"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Action != guardrails.ActionBypass {
		t.Errorf("Action = %q, want BYPASS when dlp.pii is disabled", v.Action)
	}
}

func TestPresidio_Evaluate_EnhancesOnRedact(t *testing.T) {
	analyzerURL, anonymizerURL := fakePresidio(t, true)
	p := &Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}

	cfg, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{PII: true, Action: "redact"}},
	})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	v, err := p.Evaluate(context.Background(), guardrails.DirectionRequest, []byte("my email is a@b.com"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Action != guardrails.ActionEnhance {
		t.Errorf("Action = %q, want ENHANCE on a redact-mode PII match", v.Action)
	}
	if string(v.Payload) != "my email is <REDACTED>" {
		t.Errorf("Payload = %q, want the anonymizer's returned text", v.Payload)
	}
}

func TestPresidio_Evaluate_HijacksOnBlock(t *testing.T) {
	analyzerURL, anonymizerURL := fakePresidio(t, true)
	p := &Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}

	cfg, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{PII: true, Action: "block"}},
	})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	v, err := p.Evaluate(context.Background(), guardrails.DirectionRequest, []byte("my email is a@b.com"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Action != guardrails.ActionHijack {
		t.Errorf("Action = %q, want HIJACK on a block-mode PII match", v.Action)
	}
}

func TestPresidio_Evaluate_BypassesNoMatch(t *testing.T) {
	analyzerURL, anonymizerURL := fakePresidio(t, false)
	p := &Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}

	cfg, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{PII: true, Action: "block"}},
	})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}
	v, err := p.Evaluate(context.Background(), guardrails.DirectionRequest, []byte("nothing sensitive here"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Action != guardrails.ActionBypass {
		t.Errorf("Action = %q, want BYPASS when the analyzer finds nothing", v.Action)
	}
}

func TestPresidio_RenderSidecarIsZeroValue(t *testing.T) {
	c := (&Presidio{}).RenderSidecar(platformv1alpha1.GuardrailPolicy{})
	if c.Name != "" || c.Image != "" {
		t.Errorf("RenderSidecar() = %+v, want a zero-value container (presidio is a standalone Deployment, not a sidecar)", c)
	}
}
