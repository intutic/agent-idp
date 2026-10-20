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
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEffectiveResidency(t *testing.T) {
	cases := []struct {
		policy, tenant, want string
		wantErr              bool
	}{
		{"", "", "", false},
		{"any", "eu", "EU", false},
		{"EU", "", "EU", false},
		{"EU", "eu", "EU", false},
		{"in-cluster", "EU", "in-cluster", false},
		{"US", "In-Cluster", "in-cluster", false},
		{"US", "eu", "", true},
	}
	for _, tc := range cases {
		got, err := EffectiveResidency(tc.policy, tc.tenant)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("EffectiveResidency(%q, %q) = %q, %v; want %q, err=%v", tc.policy, tc.tenant, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestCheckResidency(t *testing.T) {
	cases := []struct {
		name      string
		providers []string
		residency string
		table     map[string]string
		allowed   bool
		denied    string
	}{
		{"unconstrained", []string{"openai", "deepseek"}, "", nil, true, ""},
		{"any is unconstrained", []string{"openai"}, "any", nil, true, ""},
		{"EU tenant, EU provider", []string{"mistral"}, "eu", nil, true, ""},
		{"EU tenant, US provider", []string{"mistral", "openai"}, "EU", nil, false, "openai"},
		{"self-hosted satisfies any region", []string{"self-hosted"}, "US", nil, true, ""},
		{"in-cluster residency denies every hosted API", []string{"mistral"}, "in-cluster", nil, false, "mistral"},
		{"unknown provider is denied under residency", []string{"acme-llm"}, "EU", nil, false, "acme-llm"},
		{"table overrides defaults", []string{"openai"}, "EU", map[string]string{"openai": "EU"}, true, ""},
		{"table adds providers", []string{"acme-llm"}, "EU", map[string]string{"acme-llm": "EU"}, true, ""},
	}
	for _, tc := range cases {
		d := CheckResidency(tc.providers, tc.residency, tc.table)
		if d.Allowed != tc.allowed || d.DeniedProvider != tc.denied {
			t.Errorf("%s: got %+v, want allowed=%v denied=%q", tc.name, d, tc.allowed, tc.denied)
		}
		if !d.Allowed && d.Reason == "" {
			t.Errorf("%s: a denial must carry a reason", tc.name)
		}
	}
}

func TestLoadJurisdictions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	if table, err := LoadJurisdictions(ctx, empty, "agentidp-system"); err != nil || table != nil {
		t.Errorf("missing ConfigMap: got %v, %v; want nil, nil", table, err)
	}

	cm := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: JurisdictionsConfigMap, Namespace: "agentidp-system"}, Data: data}
	}
	good := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm(map[string]string{"acme-llm": "EU", "local": "in-cluster"})).Build()
	table, err := LoadJurisdictions(ctx, good, "agentidp-system")
	if err != nil || table["acme-llm"] != "EU" || table["local"] != "in-cluster" {
		t.Errorf("valid ConfigMap: got %v, %v", table, err)
	}

	bad := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm(map[string]string{"acme-llm": "Atlantis"})).Build()
	if _, err := LoadJurisdictions(ctx, bad, "agentidp-system"); err == nil {
		t.Error("invalid jurisdiction: want an error")
	}
}

func TestPlacementJurisdiction(t *testing.T) {
	cases := []struct {
		policy, tenant, want string
		wantErr              bool
	}{
		{"", "", "", false},
		{"any", "eu", "EU", false},
		{"in-cluster", "eu", "EU", false},
		{"EU", "in-cluster", "EU", false},
		{"in-cluster", "", "", false},
		{"US", "us", "US", false},
		{"US", "EU", "", true},
	}
	for _, tc := range cases {
		got, err := PlacementJurisdiction(tc.policy, tc.tenant)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("PlacementJurisdiction(%q, %q) = %q, %v; want %q, err=%v", tc.policy, tc.tenant, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestCheckExternalResidency(t *testing.T) {
	cases := []struct {
		agent, tenant string
		allowed       bool
	}{
		{"", "", true},
		{"US", "", true},
		{"US", "any", true},
		{"EU", "eu", true},
		{"eu", "EU", true},
		{"US", "EU", false},
		{"", "EU", false},
		{"EU", "in-cluster", false},
	}
	for _, c := range cases {
		d := CheckExternalResidency(c.agent, c.tenant)
		if d.Allowed != c.allowed {
			t.Errorf("CheckExternalResidency(%q, %q) = %+v, want allowed=%v", c.agent, c.tenant, d, c.allowed)
		}
		if !d.Allowed && d.Reason == "" {
			t.Errorf("CheckExternalResidency(%q, %q) denied without a reason", c.agent, c.tenant)
		}
	}
}
