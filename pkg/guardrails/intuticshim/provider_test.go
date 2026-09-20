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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"k8s.io/utils/ptr"
)

func TestIntutic_RenderSidecar(t *testing.T) {
	p := &Intutic{}
	c := p.RenderSidecar(platformv1alpha1.GuardrailPolicy{})

	if c.Name != SidecarContainerName {
		t.Errorf("Name = %q, want %q", c.Name, SidecarContainerName)
	}
	if c.Image != "ghcr.io/intutic/guardian:dev" {
		t.Errorf("Image = %q, want the default dev tag", c.Image)
	}
	if c.RestartPolicy == nil || *c.RestartPolicy != "Always" {
		t.Error("expected a native sidecar (RestartPolicy: Always)")
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].Name != ConfigVolumeName {
		t.Errorf("VolumeMounts = %+v", c.VolumeMounts)
	}
}

func TestIntutic_RenderSidecar_CustomImage(t *testing.T) {
	p := &Intutic{Image: "registry.example.com/guardian:v1.2.3"}
	c := p.RenderSidecar(platformv1alpha1.GuardrailPolicy{})
	if c.Image != "registry.example.com/guardian:v1.2.3" {
		t.Errorf("Image = %q, want the custom image", c.Image)
	}
}

func TestIntutic_MapPolicyThenEvaluate_Bypass(t *testing.T) {
	p := &Intutic{}
	// Secrets must be turned off explicitly. A zero-value policy used to mean "off" only
	// because the field was a plain bool; it defaults to TRUE in the CRD, so nil now reads as
	// true and an empty policy scans — which is what a real cluster has always done.
	cfg, err := p.MapPolicy(platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(false)}},
	})
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}

	verdict, err := p.Evaluate(t.Context(), guardrails.DirectionRequest, []byte("AKIAABCDEFGHIJKLMNOP"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Action != guardrails.ActionBypass {
		t.Errorf("Action = %q, want BYPASS (DLP disabled)", verdict.Action)
	}
}

func TestIntutic_MapPolicyThenEvaluate_RedactsWhenEnabled(t *testing.T) {
	p := &Intutic{}
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: string(DLPActionRedact)},
		},
	}
	cfg, err := p.MapPolicy(gp)
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}

	verdict, err := p.Evaluate(t.Context(), guardrails.DirectionRequest, []byte("AKIAABCDEFGHIJKLMNOP"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Action != guardrails.ActionEnhance {
		t.Errorf("Action = %q, want ENHANCE", verdict.Action)
	}
	if !verdict.Allow() {
		t.Error("ENHANCE should Allow()")
	}
}

func TestIntutic_MapPolicyThenEvaluate_BlocksWhenConfigured(t *testing.T) {
	p := &Intutic{}
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: string(DLPActionBlock)},
		},
	}
	cfg, err := p.MapPolicy(gp)
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}

	verdict, err := p.Evaluate(t.Context(), guardrails.DirectionRequest, []byte("AKIAABCDEFGHIJKLMNOP"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Action != guardrails.ActionHijack {
		t.Errorf("Action = %q, want HIJACK", verdict.Action)
	}
	if verdict.Allow() {
		t.Error("HIJACK should not Allow()")
	}
}

func TestIntutic_MapPolicyThenEvaluate_HoldsWhenApproveConfigured(t *testing.T) {
	// Found live building M18.7: this used to fall through to the default redact/enhance
	// branch — action=approve must produce a real HOLD, the whole point of the field.
	p := &Intutic{}
	gp := platformv1alpha1.GuardrailPolicy{
		Spec: platformv1alpha1.GuardrailPolicySpec{
			DLP: platformv1alpha1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: string(DLPActionApprove)},
		},
	}
	cfg, err := p.MapPolicy(gp)
	if err != nil {
		t.Fatalf("MapPolicy: %v", err)
	}

	verdict, err := p.Evaluate(t.Context(), guardrails.DirectionRequest, []byte("AKIAABCDEFGHIJKLMNOP"), cfg)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Action != guardrails.ActionHold {
		t.Errorf("Action = %q, want HOLD", verdict.Action)
	}
	if !verdict.Hold() {
		t.Error("expected Hold() to be true")
	}
	if verdict.Allow() {
		t.Error("HOLD must never Allow()")
	}
	if verdict.Rule != "dlp.aws-access-key-id" {
		t.Errorf("Rule = %q, want dlp.aws-access-key-id", verdict.Rule)
	}
}

func TestIntutic_HealthAndProgramEgress(t *testing.T) {
	p := &Intutic{}
	if p.Health() != metav1.ConditionTrue {
		t.Errorf("Health() = %v, want True", p.Health())
	}
	if err := p.ProgramEgress(t.Context(), &platformv1alpha1.ManagedAgent{}); err != nil {
		t.Errorf("ProgramEgress: %v", err)
	}
}

func TestIntutic_Name(t *testing.T) {
	if (&Intutic{}).Name() != "intutic" {
		t.Errorf("Name() = %q, want intutic", (&Intutic{}).Name())
	}
}
