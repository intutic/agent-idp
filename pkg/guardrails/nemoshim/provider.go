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

package nemoshim

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails/intuticshim"
)

// ProviderName is this provider's pkg/guardrails registry name, matching
// GuardrailPolicySpec.Provider's "nemo" enum value.
const ProviderName = "nemo"

// NemoShim is the "nemo" GuardrailProvider. Real enforcement does NOT happen through this
// type at request time: guardian (the "intutic" sidecar, D2's only implemented
// interception mechanism) is what actually sits in the request path for every provider
// value, including "nemo" — it delegates its prompt-injection check to the nemo-shim HTTP
// service (cmd/nemo-shim, wrapping this same package's ScanPromptInjection) whenever
// Config.Nemo.ShimURL is set (see intuticshim/proxy.go and intuticshim/nemo.go). This type
// exists so "nemo" is a real, registry-visible GuardrailProvider — for the M3 admission
// webhook's availability warning, GuardrailReconciler's ProviderNotRegistered/
// UnsupportedField checks, and Evaluate()'s one-shot conformance-test contract — not to
// duplicate a second enforcement path.
type NemoShim struct{}

var _ guardrails.Provider = (*NemoShim)(nil)

func (p *NemoShim) Name() string { return ProviderName }

// RenderSidecar returns a zero-value container: nemo-shim is a standalone Deployment (see
// charts/agent-idp/templates/guardrails/nemo.yaml), not a per-agent sidecar — the actual
// per-agent sidecar for every provider value is still guardian's own container, rendered
// by intuticshim.Intutic.RenderSidecar (see SandboxReconciler.reconcileGuardian).
func (p *NemoShim) RenderSidecar(_ platformv1alpha1.GuardrailPolicy) corev1.Container {
	return corev1.Container{}
}

// MapPolicy delegates to intuticshim.MapPolicy: regardless of which provider a
// GuardrailPolicy names, guardian is the one process that ever reads the rendered Config
// at request time (see this type's doc), so there is exactly one Config format.
func (p *NemoShim) MapPolicy(gp platformv1alpha1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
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

// Evaluate runs one inline prompt-injection check using this package's local heuristic
// directly (no network call — unlike the presidio provider, nemo-shim's detection logic
// has no external dependency to delegate to; this IS the canonical implementation, the
// same one cmd/nemo-shim's HTTP handler wraps). See the Provider interface's doc: this is
// the one-shot conformance-test contract, not the sidecar's own live HTTP proxy path.
func (p *NemoShim) Evaluate(
	_ context.Context, _ guardrails.Direction, payload []byte, cfg guardrails.GuardrailConfig,
) (guardrails.Verdict, error) {
	c, err := intuticshim.UnmarshalConfig(cfg.Raw)
	if err != nil {
		return guardrails.Verdict{}, err
	}
	if !c.PromptInjection.Enabled {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}

	matches := ScanPromptInjection(payload)
	if len(matches) == 0 {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}
	return guardrails.Verdict{
		Action: guardrails.ActionHijack, Rule: "promptinjection." + matches[0].Rule, Reason: "prompt injection pattern detected",
	}, nil
}

// ProgramEgress is a no-op: prompt-injection detection has no egress-layer concern.
func (p *NemoShim) ProgramEgress(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}

// Health always reports True: this type is a stateless config/heuristic wrapper, not the
// running nemo-shim process — its actual liveness is a pod-readiness concern this Go-level
// type has no visibility into (same rationale as intuticshim.Intutic.Health).
func (p *NemoShim) Health() metav1.ConditionStatus { return metav1.ConditionTrue }
