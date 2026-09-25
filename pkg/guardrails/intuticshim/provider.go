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
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
)

// ProviderName is this provider's pkg/guardrails registry name, matching
// GuardrailPolicySpec.Provider's "intutic" enum value.
const ProviderName = "intutic"

// SidecarPort is the fixed localhost port guardian listens on in sidecar mode — matching
// the real Intutic proxy's own convention (see this package's doc comment) so a later swap
// requires no env-contract change.
const SidecarPort = 4000

// ConfigVolumeName/ConfigMountPath name the ConfigMap volume RenderSidecar mounts
// guardian.yaml from — shared with whatever renders that ConfigMap (the GuardrailPolicy
// reconciler) and with cmd/guardian's own default config path flag. SidecarContainerName
// is both the injected container's name and its named port, used by the injection webhook
// to detect an already-injected pod (idempotency) and by anything addressing the sidecar
// by port name.
const (
	SidecarContainerName = "guardian"
	ConfigVolumeName     = "guardian-config"
	ConfigMountPath      = "/etc/guardian"
	ConfigFileName       = "guardian.yaml"
)

// Intutic is the "intutic" GuardrailProvider: guardian, the first-party sidecar shim
// implementing Intutic's own integration contract (see this package's doc comment).
type Intutic struct {
	// Image is the guardian container image reference RenderSidecar uses. Defaults to
	// "ghcr.io/intutic/guardian:dev" when empty (the hack/kind/bootstrap.sh tag).
	Image string
}

var _ guardrails.Provider = (*Intutic)(nil)

func (p *Intutic) Name() string { return ProviderName }

// RenderSidecar returns the native-sidecar container spec for gp — the operator's guardian
// renderers (pkg/sandbox.applyGuardian for the per-agent pool's SandboxTemplate,
// internal/controller/guardian.go for the per-agent Deployment) append this to a pod's
// initContainers with restartPolicy Always, per the implementation plan's D2 decision.
// Callers own setting UPSTREAM_BASE_URL/UPSTREAM_API_KEY on the returned container (the
// webhook resolves those per-pod; this method has no pod context to derive them from).
func (p *Intutic) RenderSidecar(_ platformv1beta1.GuardrailPolicy) corev1.Container {
	image := p.Image
	if image == "" {
		image = "ghcr.io/intutic/guardian:dev"
	}
	restartPolicy := corev1.ContainerRestartPolicyAlways
	return corev1.Container{
		Name:          SidecarContainerName,
		Image:         image,
		Args:          []string{"-mode=sidecar", "-config=" + ConfigMountPath + "/" + ConfigFileName},
		RestartPolicy: &restartPolicy,
		Ports:         []corev1.ContainerPort{{Name: SidecarContainerName, ContainerPort: SidecarPort}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: ConfigVolumeName, MountPath: ConfigMountPath, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
}

func boolPtr(b bool) *bool { return &b }

// EgressPort is the guardian egress gateway's CONNECT proxy port (cmd/guardian
// -mode=egress-gateway), next to the model proxy on SidecarPort.
const EgressPort = 4001

// EgressContainerName is the egress gateway container in the per-agent guardian Deployment.
const EgressContainerName = "guardian-egress"

// EgressRequested reports whether cfg asks for tool-call egress through the gateway: an
// allowlist, or a default-allow policy (which still routes through the gateway so egress is
// observed and, later, denied by a policy edit).
func EgressRequested(cfg Config) bool {
	return len(cfg.Egress.Allow) > 0 || cfg.Egress.DefaultPolicy == "allow"
}

// RenderEgressContainer is the egress gateway container: the same image and config mount as
// the model proxy, in -mode=egress-gateway on EgressPort, reading its allowlist from the
// mounted guardian.yaml (hot-reloaded).
func (p *Intutic) RenderEgressContainer() corev1.Container {
	image := p.Image
	if image == "" {
		image = "ghcr.io/intutic/guardian:dev"
	}
	return corev1.Container{
		Name:  EgressContainerName,
		Image: image,
		Args:  []string{"-mode=egress-gateway", fmt.Sprintf("-addr=:%d", EgressPort), "-config=" + ConfigMountPath + "/" + ConfigFileName},
		Ports: []corev1.ContainerPort{{Name: "egress", ContainerPort: EgressPort}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: ConfigVolumeName, MountPath: ConfigMountPath, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
}

// MapPolicy renders gp into guardian's native Config (see config.go) and wraps it as the
// Provider interface's opaque GuardrailConfig.Raw payload.
func (p *Intutic) MapPolicy(gp platformv1beta1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
	cfg, err := MapPolicy(gp)
	if err != nil {
		return guardrails.GuardrailConfig{}, err
	}
	raw, err := cfg.MarshalYAML()
	if err != nil {
		return guardrails.GuardrailConfig{}, err
	}
	return guardrails.GuardrailConfig{Raw: raw}, nil
}

// Evaluate runs one inline DLP check — the Provider interface's single-shot contract, used
// by conformance tests and any caller that isn't the sidecar's own live HTTP proxy (which
// uses Proxy.ServeHTTP directly for the full kill-switch/breaker/DLP/forward pipeline, not
// this method). Only implements the DLP leg: loop-burn is inherently stateful across many
// calls (see CircuitBreaker), which doesn't fit this interface's one-shot-per-call shape.
func (p *Intutic) Evaluate(
	_ context.Context, _ guardrails.Direction, payload []byte, cfg guardrails.GuardrailConfig,
) (guardrails.Verdict, error) {
	c, err := UnmarshalConfig(cfg.Raw)
	if err != nil {
		return guardrails.Verdict{}, fmt.Errorf("evaluating: %w", err)
	}
	if !c.DLP.Secrets {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}

	matches := ScanSecrets(payload)
	if len(matches) == 0 {
		return guardrails.Verdict{Action: guardrails.ActionBypass}, nil
	}
	switch c.DLP.Action {
	case DLPActionBlock:
		return guardrails.Verdict{
			Action: guardrails.ActionHijack, Rule: "dlp." + matches[0].Rule, Reason: "secret pattern detected",
		}, nil
	case DLPActionApprove:
		// Found live building M18.7: this method previously had no case for "approve" at
		// all, silently falling through to the same enhance/redact return as the default
		// (unset) action below — meaning a GuardrailPolicy with dlp.action=approve, routed
		// through the gateway ext-proc hook (kagent-routed/shared-warm-pool agents — the
		// ONLY callers of this method live, see this method's own doc), was redacting and
		// letting the request through instead of holding it for approval, the opposite of
		// what the CRD field says. guardian's OWN separate DLP path (Proxy.applyDLP) always
		// had this branch — this method just never mirrored it.
		return guardrails.Verdict{
			Action: guardrails.ActionHold, Rule: "dlp." + matches[0].Rule, Reason: "secret pattern detected",
		}, nil
	default: // redact
		return guardrails.Verdict{
			Action: guardrails.ActionEnhance, Rule: "dlp." + matches[0].Rule,
			Payload: RedactSecrets(payload, matches), Reason: "secret pattern redacted",
		}, nil
	}
}

// ProgramEgress is a no-op for the intutic provider: the egress gateway (a shared
// Deployment, not a per-agent resource) is entirely configured by MapPolicy's rendered
// Config at the point GuardrailPolicy changes — see EgressGateway, which takes its
// allowlist directly from that rendered config. There is no additional per-ManagedAgent
// runtime programming step the way a provider fronting a stateful network appliance (e.g.
// a cloud firewall API) might need.
func (p *Intutic) ProgramEgress(_ context.Context, _ *platformv1beta1.ManagedAgent) error {
	return nil
}

// Health always reports True: this type is a stateless config/spec builder, not the
// running sidecar process — the sidecar's own liveness is what GuardrailReady should
// actually reflect (via its /healthz probe and pod readiness), which this Go-level type has
// no visibility into.
func (p *Intutic) Health() metav1.ConditionStatus { return metav1.ConditionTrue }
