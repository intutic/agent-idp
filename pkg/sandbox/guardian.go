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

package sandbox

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/kagent"
)

// GuardianOptions wires the M6 guardian sidecar directly into an auto-created
// SandboxTemplate (see BuildSandboxTemplate). Unlike the kagent-routed model path, this
// adapter builds the whole podTemplate itself, so it injects guardian directly here rather
// than relying on a pod-mutating webhook — see this package's doc for why that's both
// simpler and fully within this adapter's own control, unlike a kagent-created pod's
// podTemplate.
//
// Container is expected to be built by intuticshim.Intutic.RenderSidecar(gp) — the single
// authoritative sidecar-shape builder — with Env still unset; BuildSandboxTemplate fills in
// the upstream env vars from the remaining fields here. When this is passed to
// BuildSandboxTemplate, that function's own modelBaseURL parameter must be
// "http://localhost:<intuticshim.SidecarPort>/v1" — routing the harness container through
// guardian — while UpstreamBaseURL below carries the real endpoint guardian itself forwards
// to; BuildSandboxTemplate does not derive one from the other, so passing the real upstream
// URL as modelBaseURL here would bypass guardian entirely.
type GuardianOptions struct {
	// Container is the sidecar's base spec (image, ports, security context, volume
	// mounts) — only Env is added by BuildSandboxTemplate.
	Container corev1.Container
	// UpstreamBaseURL is where guardian forwards requests (e.g. LiteLLM's endpoint).
	UpstreamBaseURL string
	// UpstreamAPIKeySecretName names the k8s Secret (key kagent.APIKeySecretKey) holding
	// the real credential guardian swaps in — the agent container never sees this value.
	UpstreamAPIKeySecretName string
	// ConfigMapName names the ConfigMap providing guardian.yaml, mounted at
	// intuticshim.ConfigVolumeName.
	ConfigMapName string

	// Namespace and AgentName identify this ManagedAgent to the M18/D15 durable-approval
	// path — guardian POSTs them verbatim as /v1/approvals' namespace/agentRef fields (see
	// pkg/guardrails/intuticshim.Proxy's ApprovalsAPIURL doc). Both required for that path;
	// leaving either empty (alongside ApprovalsAPIURL) disables it, falling back to the
	// pre-M18 interim hold-timeout behavior guardian has always had.
	Namespace string
	AgentName string
	// ApprovalsAPIURL is the operator's ApprovalsAPIServer base URL (e.g.
	// "http://agentidp-approvals-api.agentidp-system.svc.cluster.local:8090") — empty
	// disables the durable-approval path entirely.
	ApprovalsAPIURL string
	// DecisionLogURL, when set, is usage-ingest's decision endpoint
	// (http://usage-ingest.<system ns>.svc.cluster.local:4318/v1/decisions): guardian posts
	// every decision it makes there (GUARDIAN_DECISION_LOG_URL). Tenant is the agent's
	// tenantRef, stamped on each record (GUARDIAN_TENANT).
	DecisionLogURL string
	Tenant         string
	// EgressProxyURL, when set, is the agent's guardian egress gateway
	// (http://<agent>-guardian.<ns>.svc.cluster.local:4001); the harness container gets it as
	// HTTP(S)_PROXY (harness.ProxyEnv). Empty when the policy asks for no egress.
	EgressProxyURL string
	// Vendor, set for a vendor-hosted model, means the pod carries no guardian sidecar: the
	// harness calls the vendor through the egress gateway, trusting the agent's CA, whose
	// certificate it gets from this ConfigMap.
	Vendor *VendorOptions
	// Intutic, set for provider intutic-proxy, puts Intutic's proxy beside the guardian: the
	// guardian forwards to it on localhost, and it forwards to the guardian's relay, which
	// forwards to UpstreamBaseURL.
	Intutic *IntuticOptions
	// Gates, set for an intutic-proxy policy's toolGates, runs Intutic's tool-call gates beside
	// the harness, which asks them before each call to a platform tool.
	Gates *IntuticGatesOptions
}

// IntuticGatesOptions is the tool-call gates' sidecar (provider intutic-proxy, toolGates).
type IntuticGatesOptions struct {
	// Container is intuticshim.IntuticProxy.RenderGatesContainer's.
	Container corev1.Container
	// SOPsConfigMap names the policy's SOPs ConfigMap; empty, the gates compile none.
	SOPsConfigMap string
	// Hooks says the gates install the harness CLI's own hook gate (HarnessClass
	// capabilities.intuticHooks): the harness container gets the hooks' environment and writes
	// their events.
	Hooks bool
}

// IntuticOptions is the Intutic proxy the guardian forwards to (provider intutic-proxy).
type IntuticOptions struct {
	// Container is intuticshim.IntuticProxy.RenderProxyContainer's, its upstream the relay.
	Container corev1.Container
	// SOPsConfigMap names the policy's SOPs ConfigMap; empty runs the proxy with none.
	SOPsConfigMap string
}

// guardianUpstream is where the guardian forwards: the Intutic proxy beside it, or the upstream.
func (opts *GuardianOptions) guardianUpstream() string {
	if opts.Intutic != nil {
		return intuticshim.IntuticProxyURL
	}
	return opts.UpstreamBaseURL
}

// IntuticPodParts are the containers and volumes the Intutic proxy adds to the guardian's pod:
// none without it.
func IntuticPodParts(opts *GuardianOptions) ([]corev1.Container, []corev1.Volume) {
	if opts.Intutic == nil {
		return nil, nil
	}
	return []corev1.Container{opts.Intutic.Container}, intuticshim.IntuticVolumes(opts.Intutic.SOPsConfigMap)
}

// VendorOptions is what a vendor-hosted model's sandbox gets in place of the sidecar.
type VendorOptions struct {
	// CACertConfigMap holds the agent's egress CA certificate under CACertKey.
	CACertConfigMap, CACertKey string
}

// EgressCAMountDir is where a vendor agent's harness finds the egress CA certificate;
// EgressCAEnvVar names the file (arc-shim builds a trust bundle from it).
const (
	EgressCAMountDir = "/etc/agentidp/egress-ca"
	EgressCAEnvVar   = "AGENTIDP_EGRESS_CA"
	egressCAVolume   = "egress-ca"
)

// GuardianEnv is the guardian process's environment contract (cmd/guardian runSidecar): the
// upstream it forwards to, the real credential it swaps in (from a Secret, never inline) and,
// when configured, the durable-approval path. Shared by the sidecar (applyGuardian) and the
// per-agent guardian Deployment (internal/controller/guardian.go) so the two never drift.
func GuardianEnv(opts *GuardianOptions) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "GUARDIAN_UPSTREAM_BASE_URL", Value: opts.guardianUpstream()},
		{Name: "GUARDIAN_UPSTREAM_API_KEY", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: opts.UpstreamAPIKeySecretName},
				Key:                  kagent.APIKeySecretKey,
			},
		}},
	}
	// Optional: the M18/D15 durable-approval path. Omitted entirely (not just set empty)
	// when ApprovalsAPIURL is unset, so cmd/guardian's own os.Getenv-based (not
	// requireEnv-based) reads see a genuinely absent var, not an empty-string one — both
	// read the same way in Go, but omitting keeps kubectl describe's env list honest about
	// what's actually configured.
	if opts.ApprovalsAPIURL != "" {
		env = append(env,
			corev1.EnvVar{Name: "GUARDIAN_APPROVALS_API_URL", Value: opts.ApprovalsAPIURL},
			corev1.EnvVar{Name: "GUARDIAN_NAMESPACE", Value: opts.Namespace},
			corev1.EnvVar{Name: "GUARDIAN_AGENT_NAME", Value: opts.AgentName},
		)
	}
	if opts.Intutic != nil {
		env = append(env, corev1.EnvVar{Name: "GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL", Value: opts.UpstreamBaseURL})
	}
	// Slice G: decision logs. Same omit-when-unset rule; the identity vars above are what
	// the guardian keys its records by, so a decision-log URL without them is not rendered.
	if opts.DecisionLogURL != "" && opts.ApprovalsAPIURL != "" {
		env = append(env, corev1.EnvVar{Name: "GUARDIAN_DECISION_LOG_URL", Value: opts.DecisionLogURL})
		if opts.Tenant != "" {
			env = append(env, corev1.EnvVar{Name: "GUARDIAN_TENANT", Value: opts.Tenant})
		}
	}
	return env
}

// applyGuardian mutates podSpec (a map[string]any, the same shape BuildSandboxTemplate
// builds everything else in) to add the guardian sidecar container and its config volume.
func applyGuardian(podSpec map[string]any, opts *GuardianOptions) error {
	container := opts.Container
	container.Env = append(container.Env, GuardianEnv(opts)...)

	containerMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&container)
	if err != nil {
		return fmt.Errorf("converting guardian sidecar container: %w", err)
	}

	containers, _ := podSpec["containers"].([]any)
	podSpec["containers"] = append(containers, containerMap)

	volumes, _ := podSpec["volumes"].([]any)
	podSpec["volumes"] = append(volumes, map[string]any{
		jsonKeyName: intuticshim.ConfigVolumeName,
		"configMap": map[string]any{
			jsonKeyName: opts.ConfigMapName,
		},
	})
	intuticContainers, intuticVolumes := IntuticPodParts(opts)
	for _, c := range intuticContainers {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&c)
		if err != nil {
			return fmt.Errorf("converting the Intutic proxy container: %w", err)
		}
		podSpec["containers"] = append(podSpec["containers"].([]any), m)
	}
	for _, v := range intuticVolumes {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&v)
		if err != nil {
			return fmt.Errorf("converting the Intutic proxy volume: %w", err)
		}
		podSpec["volumes"] = append(podSpec["volumes"].([]any), m)
	}
	return nil
}

// applyGates adds the tool-call gates' sidecar to podSpec, with their shared volumes and the
// SOPs (unless the Intutic proxy's already brought them), and mounts the shared volume into the
// harness container read-only: the gates' snapshot, approvals and hook scripts are theirs to write.
func applyGates(podSpec map[string]any, harnessContainer map[string]any, gates *IntuticGatesOptions) error {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&gates.Container)
	if err != nil {
		return fmt.Errorf("converting the Intutic gates container: %w", err)
	}
	containers, _ := podSpec["containers"].([]any)
	podSpec["containers"] = append(containers, m)
	volumes, _ := podSpec["volumes"].([]any)
	wanted := intuticshim.IntuticGatesVolumes()
	hasSOPs := false
	for _, v := range volumes {
		if vm, _ := v.(map[string]any); vm[jsonKeyName] == intuticshim.IntuticSOPsVolumeName {
			hasSOPs = true
		}
	}
	if !hasSOPs {
		wanted = append(wanted, intuticshim.IntuticSOPsVolume(gates.SOPsConfigMap))
	}
	for _, v := range wanted {
		vm, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&v)
		if err != nil {
			return fmt.Errorf("converting the Intutic gates volume: %w", err)
		}
		volumes = append(volumes, vm)
	}
	podSpec["volumes"] = volumes
	mounts, _ := harnessContainer["volumeMounts"].([]any)
	mounts = append(mounts, map[string]any{
		jsonKeyName: intuticshim.IntuticGatesVolumeName, "mountPath": intuticshim.IntuticGatesMountPath, "readOnly": true})
	if gates.Hooks {
		// The CLI's hook scripts record review requests in their events directory, which the
		// sidecar drains: the one place in the volume the harness writes.
		mounts = append(mounts, map[string]any{jsonKeyName: intuticshim.IntuticEventsVolumeName, "mountPath": intuticshim.IntuticGatesEventsPath})
		env, _ := harnessContainer["env"].([]any)
		for _, e := range intuticshim.IntuticHookEnv() {
			env = append(env, map[string]any{jsonKeyName: e.Name, "value": e.Value})
		}
		harnessContainer["env"] = env
	}
	harnessContainer["volumeMounts"] = mounts
	return nil
}
