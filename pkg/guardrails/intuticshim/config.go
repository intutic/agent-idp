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
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"k8s.io/utils/ptr"
)

// DLPAction mirrors GuardrailDLPSpec.Action's enum (redact;block;approve).
type DLPAction string

const (
	DLPActionRedact  DLPAction = "redact"
	DLPActionBlock   DLPAction = "block"
	DLPActionApprove DLPAction = "approve"
)

// Config is guardian's own native configuration format (rendered from a GuardrailPolicy by
// MapPolicy, marshaled to guardian.yaml, and mounted into the sidecar). Deliberately a
// separate type from platformv1beta1.GuardrailPolicySpec — this is the provider-native
// shape the Provider interface's MapPolicy contract calls for, not a re-export of the CRD
// type, so guardian's on-disk format can evolve independently of the CRD schema.
type Config struct {
	// KillSwitch, when true, makes guardian refuse every request unconditionally — the
	// fastest possible fail-closed lever (flip via ConfigMap + fsnotify reload, no pod
	// restart needed), for an operator responding to an active incident.
	KillSwitch bool `json:"killSwitch"`

	DLP struct {
		Secrets bool `json:"secrets"`
		// PII enables Presidio-delegated PII detection/masking — see Presidio below for
		// the backing service this calls. Meaningless without Presidio.AnalyzerURL set;
		// see applyDLP in proxy.go for the fail-closed behavior when it's requested but
		// unreachable/unconfigured.
		PII    bool      `json:"pii"`
		Action DLPAction `json:"action"`
	} `json:"dlp"`

	LoopBurn struct {
		MaxCallsPerMin int32   `json:"maxCallsPerMin"`
		MaxUSDPerRun   float64 `json:"maxUSDPerRun"`
		// MaxCallsPerSession caps the model calls one session (x-agentidp-session) may make
		// through this guardian — ManagedAgent.spec.guardrails.maxLoopIterations. Only counted
		// for calls that carry a session header (a call without one belongs to no session,
		// and a per-process cap would end an agent's life at N calls); zero disables.
		MaxCallsPerSession int32         `json:"maxCallsPerSession,omitempty"`
		Action             BreakerAction `json:"action"`
	} `json:"loopBurn"`

	// CircuitBreaker configures the aggregate error-rate breaker — see
	// GuardrailCircuitBreakerSpec and the ErrorRateBreaker type in breaker.go for the
	// enforcement side. Zero ErrorRatePercent means the breaker never trips (mirrors
	// LoopBurn's zero-disables convention).
	CircuitBreaker struct {
		ErrorRatePercent int32         `json:"errorRatePercent"`
		WindowSeconds    int32         `json:"windowSeconds"`
		CooldownSeconds  int32         `json:"cooldownSeconds"`
		Action           BreakerAction `json:"action"`
	} `json:"circuitBreaker"`

	// Egress carries the tool-call egress allowlist — populated here so a caller
	// constructing an EgressGateway (see that type) has a single source of truth instead
	// of a second, independently-configured path. See MapPolicy's doc for why this was
	// previously silently dropped.
	Egress struct {
		Allow         []string `json:"allow"`
		DefaultPolicy string   `json:"defaultPolicy"`
	} `json:"egress"`

	// Vendor, set for an agent whose model a vendor hosts (ManagedAgent.spec.model.backend
	// Vendor), makes the egress gateway intercept the vendor's hosts (Interceptor). The CA it
	// signs them with and the vendor's credential are mounted beside this file, from Secrets;
	// nothing here is secret.
	Vendor *VendorConfig `json:"vendor,omitempty"`

	// PromptInjection mirrors GuardrailPromptInjectionSpec. Enforced by delegating to the
	// nemo-shim backing service (see Nemo below) — guardian itself implements no local
	// prompt-injection heuristic of its own.
	PromptInjection struct {
		Enabled bool `json:"enabled"`
	} `json:"promptInjection"`

	// Presidio configures PII-detection delegation, active when DLP.PII is true.
	// AnalyzerURL/AnonymizerURL point at a real Microsoft Presidio analyzer/anonymizer
	// deployment (see charts/agent-idp/templates/guardrails/presidio.yaml) — sourced from
	// GuardrailPolicySpec.ProviderConfig's "presidio.analyzerUrl"/"presidio.anonymizerUrl"
	// keys (see MapPolicy), not baked into the pod as env vars, so a policy edit
	// propagates through guardian's existing fsnotify hot-reload without a pod restart.
	// Entities restricts which PII entity types Presidio scans for; empty means Presidio's
	// own full default entity set.
	Presidio struct {
		AnalyzerURL   string   `json:"analyzerUrl,omitempty"`
		AnonymizerURL string   `json:"anonymizerUrl,omitempty"`
		Entities      []string `json:"entities,omitempty"`
	} `json:"presidio,omitempty"`

	// Nemo configures prompt-injection delegation, active when PromptInjection.Enabled is
	// true. ShimURL points at nemo-shim (images/nemo-shim) — a first-party heuristic
	// prompt-injection detector, NOT a deployment of the real NVIDIA NeMo Guardrails
	// project (see nemoshim's package doc for why: NeMo Guardrails' real integration
	// surface is a Python rails-config library, not a stable standalone REST API this Go
	// operator can deploy against, unlike Presidio's genuine, stable HTTP contract).
	// ProviderConfig key: "nemo.shimUrl".
	Nemo struct {
		ShimURL string `json:"shimUrl,omitempty"`
	} `json:"nemo,omitempty"`

	// PassthroughBearer keeps a caller's own Authorization instead of swapping in
	// UpstreamAPIKey when the caller presents a real one (anything but PlaceholderBearer).
	// Set for the per-agent guardian Deployment on kagent 1.0, where the caller is a Substrate
	// actor carrying its session's LiteLLM key (Part 1 S4); the sidecar keeps swapping, since
	// a sandboxed harness holds no credential of its own.
	PassthroughBearer bool `json:"passthroughBearer,omitempty"`
	// PlaceholderBearer is the token the operator hands non-credentialed callers; a request
	// carrying it (or none) always gets UpstreamAPIKey.
	PlaceholderBearer string `json:"placeholderBearer,omitempty"`
	// CallerBearerRequired refuses a call that carries no key of its own (none, or
	// PlaceholderBearer), where PassthroughBearer would swap in UpstreamAPIKey: set for an
	// External agent's model endpoint, which the gateway exposes off the cluster.
	CallerBearerRequired bool `json:"callerBearerRequired,omitempty"`

	// Intutic says the upstream is Intutic's proxy (provider intutic-proxy, intutic.go): the
	// refusals it answers with are recorded as this guardian's decisions.
	Intutic bool `json:"intutic,omitempty"`

	// Audit mirrors GuardrailAuditSpec.
	Audit struct {
		OTel bool `json:"otel"`
	} `json:"audit"`

	// Intercept mirrors GuardrailInterceptSpec. Carried through for completeness/audit
	// even though guardian only ever implements the "sidecar" mode itself (RenderSidecar
	// is what actually acts on this, not the proxy at runtime).
	Intercept struct {
		Mode string `json:"mode"`
		MTLS bool   `json:"mtls"`
	} `json:"intercept"`

	// Mode mirrors GuardrailPolicySpec.Mode (inline;async).
	Mode string `json:"mode"`

	// ProviderConfig mirrors GuardrailPolicySpec.ProviderConfig — opaque provider-specific
	// settings not modeled by any typed field above.
	ProviderConfig map[string]string `json:"providerConfig,omitempty"`
}

// MarshalYAML renders cfg as guardian.yaml.
func (c Config) MarshalYAML() ([]byte, error) {
	b, err := yaml.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("marshaling guardian config: %w", err)
	}
	return b, nil
}

// UnmarshalConfig parses guardian.yaml back into a Config — used by cmd/guardian to load
// its mounted config, and by fsnotify-triggered hot reload.
func UnmarshalConfig(data []byte) (Config, error) {
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("parsing guardian config: %w", err)
	}
	return c, nil
}

// MapPolicy translates a GuardrailPolicy into guardian's native Config — the Provider
// interface's MapPolicy contract for the "intutic" provider. Every field on
// GuardrailPolicySpec is mapped here (M14 closed the previous gap where Egress,
// PromptInjection, Audit, Intercept, Mode, and ProviderConfig were silently dropped —
// nothing in this function's return path drops a field it doesn't recognize; a genuinely
// unsupported combination is the caller's job to detect via UnsupportedField, since this
// function's contract is translation, not policy enforcement).
func MapPolicy(gp platformv1beta1.GuardrailPolicy) (Config, error) {
	var c Config
	// nil means true for these three: they default to true in the CRD and are pointers so an
	// explicit false survives a typed-client write (see GuardrailDLPSpec.Secrets).
	c.DLP.Secrets = ptr.Deref(gp.Spec.DLP.Secrets, true)
	c.DLP.PII = gp.Spec.DLP.PII
	c.DLP.Action = DLPAction(orDefault(gp.Spec.DLP.Action, string(DLPActionRedact)))

	c.LoopBurn.MaxCallsPerMin = gp.Spec.LoopBurn.MaxToolCallsPerMin
	if gp.Spec.LoopBurn.MaxUSDPerRun != nil {
		c.LoopBurn.MaxUSDPerRun = gp.Spec.LoopBurn.MaxUSDPerRun.AsApproximateFloat64()
	}
	c.LoopBurn.Action = BreakerAction(orDefault(gp.Spec.LoopBurn.Action, string(BreakerActionKill)))

	c.CircuitBreaker.ErrorRatePercent = gp.Spec.CircuitBreaker.ErrorRatePercent
	c.CircuitBreaker.WindowSeconds = orDefaultInt32(gp.Spec.CircuitBreaker.WindowSeconds, 60)
	c.CircuitBreaker.CooldownSeconds = orDefaultInt32(gp.Spec.CircuitBreaker.CooldownSeconds, 300)
	c.CircuitBreaker.Action = BreakerAction(orDefault(gp.Spec.CircuitBreaker.Action, string(BreakerActionBlock)))

	c.Egress.Allow = gp.Spec.Egress.Allow
	c.Egress.DefaultPolicy = orDefault(gp.Spec.Egress.DefaultPolicy, "deny")

	c.PromptInjection.Enabled = gp.Spec.PromptInjection.Enabled

	c.Audit.OTel = ptr.Deref(gp.Spec.Audit.OTel, true)

	c.Intercept.Mode = orDefault(gp.Spec.Intercept.Mode, "sidecar")
	c.Intercept.MTLS = ptr.Deref(gp.Spec.Intercept.MTLS, true)

	c.Mode = orDefault(gp.Spec.Mode, "inline")

	c.ProviderConfig = gp.Spec.ProviderConfig
	c.Presidio.AnalyzerURL = gp.Spec.ProviderConfig["presidio.analyzerUrl"]
	c.Presidio.AnonymizerURL = gp.Spec.ProviderConfig["presidio.anonymizerUrl"]
	if entities := gp.Spec.ProviderConfig["presidio.entities"]; entities != "" {
		c.Presidio.Entities = strings.Split(entities, ",")
	}
	c.Nemo.ShimURL = gp.Spec.ProviderConfig["nemo.shimUrl"]
	c.Intutic = gp.Spec.Provider == IntuticProxyProviderName

	return c, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func orDefaultInt32(v, def int32) int32 {
	if v == 0 {
		return def
	}
	return v
}

// Defaults are the platform-provided backing services a GuardrailPolicy may leave implicit:
// the chart's Presidio analyzer/anonymizer and nemo-shim endpoints, handed to the operator as
// PRESIDIO_ANALYZER_URL / PRESIDIO_ANONYMIZER_URL / NEMO_SHIM_URL. A policy's own providerConfig
// entries win; a policy that asks for dlp.pii or promptInjection without either is what the
// guardrail facet reports as UnsupportedField.
type Defaults struct {
	PresidioAnalyzerURL   string
	PresidioAnonymizerURL string
	NemoShimURL           string
}

// MapPolicyWithDefaults is MapPolicy with d filling the backing-service URLs the policy left
// empty.
func MapPolicyWithDefaults(gp platformv1beta1.GuardrailPolicy, d Defaults) (Config, error) {
	c, err := MapPolicy(gp)
	if err != nil {
		return c, err
	}
	c.Presidio.AnalyzerURL = orDefault(c.Presidio.AnalyzerURL, d.PresidioAnalyzerURL)
	c.Presidio.AnonymizerURL = orDefault(c.Presidio.AnonymizerURL, d.PresidioAnonymizerURL)
	c.Nemo.ShimURL = orDefault(c.Nemo.ShimURL, d.NemoShimURL)
	return c, nil
}

// ApplyAgentOverrides layers a ManagedAgent's inline guardrail fields over the policy's
// config ("inline fields below override it", GuardrailSpec's doc): egressAllowlist replaces
// the egress allowlist, costCeilingUSD the per-run budget, maxLoopIterations the per-session
// call cap. Fields the agent leaves unset keep the policy's values.
func (c Config) ApplyAgentOverrides(g platformv1beta1.GuardrailSpec) Config {
	if len(g.EgressAllowlist) > 0 {
		c.Egress.Allow = append([]string(nil), g.EgressAllowlist...)
	}
	if g.CostCeilingUSD != nil {
		c.LoopBurn.MaxUSDPerRun = g.CostCeilingUSD.AsApproximateFloat64()
	}
	if g.MaxLoopIterations > 0 {
		c.LoopBurn.MaxCallsPerSession = g.MaxLoopIterations
	}
	return c
}
