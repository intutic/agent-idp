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

// Package presidio implements the "presidio" GuardrailProvider — PII detection/masking
// delegated to a real Microsoft Presidio analyzer + anonymizer deployment (a genuine,
// stable, well-documented open-source project with an actual standalone REST API; see
// https://microsoft.github.io/presidio/). Unlike pkg/guardrails/nemoshim (a first-party
// heuristic stand-in, documented as such because no comparable real integration surface
// exists for NeMo Guardrails), this package is a real, direct integration.
package presidio

import (
	"context"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails/intuticshim"
)

// ProviderName is this provider's pkg/guardrails registry name, matching
// GuardrailPolicySpec.Provider's "presidio" enum value.
const ProviderName = "presidio"

// Presidio is the "presidio" GuardrailProvider. As with nemoshim.NemoShim, real
// enforcement at request time happens inside guardian (the "intutic" sidecar, D2's only
// implemented interception mechanism) — guardian delegates its PII scan to a real Presidio
// analyzer/anonymizer deployment whenever Config.Presidio.AnalyzerURL/AnonymizerURL are set
// (see intuticshim/proxy.go and intuticshim/presidio.go, which this type's Evaluate reuses
// directly rather than duplicating the HTTP-calling logic). This type exists so "presidio"
// is a real, registry-visible GuardrailProvider for availability checks and the Evaluate()
// one-shot conformance contract.
type Presidio struct {
	// AnalyzerURL/AnonymizerURL are this Provider's own defaults for Evaluate() calls that
	// don't carry a GuardrailPolicy-level override in ProviderConfig — set at registration
	// time in cmd/main.go from PRESIDIO_ANALYZER_URL/PRESIDIO_ANONYMIZER_URL env vars, the
	// same nil-unless-configured pattern cmd/main.go already uses for the LiteLLM client.
	AnalyzerURL   string
	AnonymizerURL string
	// HTTPClient is used for Evaluate's Presidio calls. Defaults to a client with a 10s
	// timeout when nil — Evaluate is a one-shot conformance-test/diagnostic path, not a
	// hot-path forward, so a tighter timeout than guardian's own 30s is appropriate.
	HTTPClient *http.Client
}

var _ guardrails.Provider = (*Presidio)(nil)

func (p *Presidio) Name() string { return ProviderName }

// RenderSidecar returns a zero-value container: Presidio's analyzer/anonymizer are a
// standalone Deployment (see charts/agent-idp/templates/guardrails/presidio.yaml), not a
// per-agent sidecar — the per-agent sidecar for every provider value is still guardian's
// own container (see intuticshim.Intutic.RenderSidecar).
func (p *Presidio) RenderSidecar(_ platformv1alpha1.GuardrailPolicy) corev1.Container {
	return corev1.Container{}
}

// MapPolicy delegates to intuticshim.MapPolicy — see nemoshim.NemoShim.MapPolicy's doc for
// why there is exactly one Config format regardless of the resolved provider.
func (p *Presidio) MapPolicy(gp platformv1alpha1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
	cfg, err := intuticshim.MapPolicy(gp)
	if err != nil {
		return guardrails.GuardrailConfig{}, err
	}
	raw, err := cfg.MarshalYAML()
	if err != nil {
		return guardrails.GuardrailConfig{}, err
	}
	return guardrails.GuardrailConfig{Raw: raw}, nil
}

// Evaluate runs one inline PII check against a real Presidio deployment — the resolved
// Config's own Presidio.AnalyzerURL/AnonymizerURL take precedence (a per-policy override
// via ProviderConfig), falling back to this Provider's own AnalyzerURL/AnonymizerURL
// fields. See the Provider interface's doc: this is the one-shot conformance-test
// contract, not the sidecar's own live HTTP proxy path (that's intuticshim.Proxy.applyDLP,
// which reuses the same intuticshim.PresidioAnalyze/PresidioAnonymize functions this
// method calls).
func (p *Presidio) Evaluate(
	ctx context.Context, _ guardrails.Direction, payload []byte, cfg guardrails.GuardrailConfig,
) (guardrails.Verdict, error) {
	c, err := intuticshim.UnmarshalConfig(cfg.Raw)
	if err != nil {
		return guardrails.Verdict{}, err
	}
	if !c.DLP.PII {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}
	if c.Presidio.AnalyzerURL == "" {
		c.Presidio.AnalyzerURL = p.AnalyzerURL
	}
	if c.Presidio.AnonymizerURL == "" {
		c.Presidio.AnonymizerURL = p.AnonymizerURL
	}

	results, err := intuticshim.PresidioAnalyze(ctx, p.httpClient(), c, payload)
	if err != nil {
		return guardrails.Verdict{}, err
	}
	if len(results) == 0 {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}

	if c.DLP.Action == intuticshim.DLPActionBlock {
		return guardrails.Verdict{
			Action: guardrails.ActionHijack, Rule: "dlp.presidio." + results[0].EntityType, Reason: "PII detected",
		}, nil
	}
	redacted, err := intuticshim.PresidioAnonymize(ctx, p.httpClient(), c, payload, results)
	if err != nil {
		return guardrails.Verdict{}, err
	}
	return guardrails.Verdict{
		Action: guardrails.ActionEnhance, Rule: "dlp.presidio." + results[0].EntityType,
		Payload: redacted, Reason: "PII redacted",
	}, nil
}

// ProgramEgress is a no-op: PII detection has no egress-layer concern.
func (p *Presidio) ProgramEgress(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}

// Health always reports True — see nemoshim.NemoShim.Health's identical rationale.
func (p *Presidio) Health() metav1.ConditionStatus { return metav1.ConditionTrue }

func (p *Presidio) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}
