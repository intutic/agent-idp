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

package providerrouter

import (
	"testing"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

const (
	providerAnthropic  = "anthropic"
	providerSelfHosted = "self-hosted"
	providerDeepseek   = "deepseek"
	providerQwen       = "qwen"
)

func TestEvaluate(t *testing.T) {
	prcDenied := platformv1alpha1.ProviderPolicySpec{
		AllowedProviders:    []string{providerAnthropic, providerSelfHosted},
		DeniedJurisdictions: []string{JurisdictionPRC},
	}
	anthropicAndQwenAllowed := platformv1alpha1.ProviderPolicySpec{
		AllowedProviders:    []string{providerAnthropic, providerQwen},
		DeniedJurisdictions: []string{JurisdictionPRC},
	}

	cases := []struct {
		name       string
		preference []string
		pp         platformv1alpha1.ProviderPolicySpec
		wantAllow  bool
		wantDenied string
	}{
		{
			name:       "allowed provider passes",
			preference: []string{providerAnthropic},
			pp:         prcDenied,
			wantAllow:  true,
		},
		{
			name:       "self-hosted is in-cluster, never PRC-denied",
			preference: []string{providerSelfHosted},
			pp:         prcDenied,
			wantAllow:  true,
		},
		{
			name:       "provider not in allowedProviders is denied",
			preference: []string{providerDeepseek},
			pp:         prcDenied,
			wantAllow:  false,
			wantDenied: providerDeepseek,
		},
		{
			name:       "PRC-hosted provider even if allowlisted is denied by jurisdiction",
			preference: []string{providerAnthropic, providerQwen},
			pp:         anthropicAndQwenAllowed,
			wantAllow:  false,
			wantDenied: providerQwen,
		},
		{
			name:       "fallback chain evaluated in order, first denial wins",
			preference: []string{providerDeepseek, providerAnthropic},
			pp:         prcDenied,
			wantAllow:  false,
			wantDenied: providerDeepseek,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.preference, tc.pp, nil)
			if got.Allowed != tc.wantAllow {
				t.Fatalf("Allowed = %v, want %v (reason: %s)", got.Allowed, tc.wantAllow, got.Reason)
			}
			if !tc.wantAllow && got.DeniedProvider != tc.wantDenied {
				t.Fatalf("DeniedProvider = %q, want %q", got.DeniedProvider, tc.wantDenied)
			}
		})
	}
}
