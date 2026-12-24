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
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
)

// ClaimName is the deterministic name of the agent-scoped SandboxClaim generated for ma —
// with sandbox.scope=agent every ManagedAgent owns at most one claim. With scope=session
// (M5b) the agent owns none and every AgentSession owns one, named by SessionClaimName.
func ClaimName(ma *platformv1beta1.ManagedAgent) string { return ma.Name + "-sandbox" }

// SessionClaimName is the deterministic name of an AgentSession's own SandboxClaim.
func SessionClaimName(session *platformv1beta1.AgentSession) string { return session.Name + "-sandbox" }

// TemplateName and WarmPoolName are the deterministic names of the per-agent
// SandboxTemplate/SandboxWarmPool this adapter auto-creates when ma.Spec.Sandbox.WarmPool
// is empty (the cold-start fallback — see BuildClaim's doc).
func TemplateName(ma *platformv1beta1.ManagedAgent) string { return ma.Name + "-sandbox-template" }
func WarmPoolName(ma *platformv1beta1.ManagedAgent) string { return ma.Name + "-sandbox-pool" }

// harnessContainerName is the fixed name of the harness container in every SandboxTemplate
// this adapter builds — used to target it in additionalPodMetadata/env by convention.
const harnessContainerName = "harness"

// WorkspaceVolumeName is the volume claim template (and pod volume) carrying
// spec.sandbox.workspace; agent-sandbox names the PVC "<WorkspaceVolumeName>-<sandbox>".
const WorkspaceVolumeName = "workspace"

// DefaultWorkspaceMountPath is where the workspace is mounted when spec.sandbox.workspace
// leaves mountPath empty (the CRD defaults it to the same value).
const DefaultWorkspaceMountPath = "/workspace"

func workspaceMountPath(w *platformv1beta1.SandboxWorkspace) string {
	if w.MountPath != "" {
		return w.MountPath
	}
	return DefaultWorkspaceMountPath
}

// BuildClaim renders a SandboxClaim referencing warmPoolName. Deliberately never sets
// spec.env: doing so would force this claim to always cold-start (see this package's doc
// comment) and, for the shared-pool path, would still only override the *values* on the
// pool's fixed image, not let a caller change images — so per-agent configuration belongs
// in a per-agent SandboxTemplate's podTemplate (see BuildSandboxTemplate), never here.
// spec.lifecycle (TTL) is intentionally NOT set here either: the sandbox sub-reconciler
// bootstraps it once, under a distinct field manager, on first successful claim creation
// (see internal/controller/sandbox_agentsandbox.go) — folding a fresh "now + ttlSeconds"
// into this builder's desired state would reset the deadline forward on every reconcile,
// defeating TTL entirely.
//
// Also deliberately never sets spec.additionalPodMetadata: verified empirically (kind,
// Aug 2026) that SandboxClaim rejects any label whose domain isn't in the claim
// controller's --allowed-label-domains allowlist (default: sandbox.users.io only) with
// "label domain \"platform.agentidp.io\" is not in the allowlist" — our own label domain
// isn't reachable there without reconfiguring agent-sandbox's controller flags, a
// cluster-wide change this adapter has no way to make per-claim. Pod-level identification
// for metering/NetworkPolicy scoping uses agent-sandbox's own claim-uid label
// (SandboxIDLabel) instead; the claim OBJECT itself still carries our labels via SetLabels
// below, which the Applier/GC sweeper read directly and which is unaffected by this
// restriction (it only governs labels propagated onto the Pod).
func BuildClaim(ma *platformv1beta1.ManagedAgent, warmPoolName string) (*unstructured.Unstructured, error) {
	return BuildNamedClaim(ma.Namespace, ClaimName(ma), warmPoolName, map[string]string{platformv1beta1.LabelAgent: ma.Name})
}

// BuildSessionClaim renders session's own SandboxClaim (sandbox.scope=session, M5b) against
// the same pool the agent would have claimed from, labelled with both the agent and the
// session so teardown and the GC sweeper can find every claim of an agent. Everything
// BuildClaim's doc says about env, lifecycle and additionalPodMetadata applies unchanged.
func BuildSessionClaim(session *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent, warmPoolName string) (*unstructured.Unstructured, error) {
	return BuildNamedClaim(session.Namespace, SessionClaimName(session), warmPoolName, map[string]string{
		platformv1beta1.LabelAgent:   ma.Name,
		platformv1beta1.LabelSession: session.Name,
	})
}

// BuildNamedClaim is the one claim renderer both BuildClaim and BuildSessionClaim delegate to:
// a warmPoolRef and labels, nothing else.
func BuildNamedClaim(namespace, name, warmPoolName string, labels map[string]string) (*unstructured.Unstructured, error) {
	if warmPoolName == "" {
		return nil, fmt.Errorf("BuildClaim: warmPoolName must not be empty")
	}

	spec := map[string]any{
		"warmPoolRef": map[string]any{jsonKeyName: warmPoolName},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SandboxClaimGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	u.SetLabels(labels)
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building SandboxClaim spec: %w", err)
	}
	return u, nil
}

// setResources puts sandbox.resources on the harness container, when it has any.
func setResources(container map[string]any, r corev1.ResourceRequirements) error {
	if len(r.Requests)+len(r.Limits) == 0 {
		return nil
	}
	resources, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&r)
	if err != nil {
		return fmt.Errorf("converting sandbox.resources: %w", err)
	}
	container["resources"] = resources
	return nil
}

// workspaceClaim is the claim template of the agent's workspace.
func workspaceClaim(workspace *platformv1beta1.SandboxWorkspace) map[string]any {
	claim := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": workspace.Size.String()}},
	}
	if workspace.StorageClassName != nil {
		claim["storageClassName"] = *workspace.StorageClassName
	}
	return map[string]any{"metadata": map[string]any{jsonKeyName: WorkspaceVolumeName}, "spec": claim}
}

// BuildSandboxTemplate renders the per-agent SandboxTemplate backing the cold-start
// fallback path: a dedicated, zero-replica pool built around image and this agent's own
// harness env, RuntimeClass, and NetworkPolicy shape. Only used when the caller has no
// shared warm pool to claim against (empty ma.Spec.Sandbox.WarmPool at admission — see the
// ManagedAgent defaulting webhook, which leaves it empty specifically for Custom harnesses
// bringing their own image).
//
// guardian, when non-nil, adds the M6 guardian sidecar to the pod — see GuardianOptions'
// doc for the modelBaseURL contract this requires from the caller (it must already be
// "http://localhost:<port>/v1" when guardian is set, not the real upstream).
func BuildSandboxTemplate(
	ma *platformv1beta1.ManagedAgent, hc harness.Container, modelBaseURL, modelName, agentNamespace, kagentNamespace, systemNamespace string,
	guardian *GuardianOptions, tools []harness.ResolvedTool, a2aURL string, systemIngress []map[string]string,
) (*unstructured.Unstructured, error) {
	if hc.Image == "" {
		return nil, fmt.Errorf("BuildSandboxTemplate: image must not be empty")
	}

	container := map[string]any{
		jsonKeyName: harnessContainerName,
		"image":     hc.Image,
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
	}
	if err := setResources(container, ma.Spec.Sandbox.Resources); err != nil {
		return nil, err
	}
	if len(hc.Command) > 0 {
		container["command"] = stringsToAny(hc.Command)
	}
	if len(hc.Args) > 0 {
		container["args"] = stringsToAny(hc.Args)
	}
	env := harness.BuildEnv(ma, modelBaseURL, modelName, tools, a2aURL)
	if guardian != nil {
		env = append(env, harness.ProxyEnv(guardian.EgressProxyURL, tools...)...)
	}
	vendor := guardian != nil && guardian.Vendor != nil
	if vendor {
		env = append(env, map[string]any{jsonKeyName: EgressCAEnvVar, "value": EgressCAMountDir + "/" + guardian.Vendor.CACertKey})
	}
	gates := guardian != nil && guardian.Gates != nil
	if gates {
		env = append(env, map[string]any{jsonKeyName: harness.IntuticGateURLEnvVar, "value": intuticshim.IntuticGateURL})
	}
	workspace := ma.Spec.Sandbox.Workspace
	if workspace != nil {
		env = append(env, map[string]any{jsonKeyName: harness.WorkspaceEnvVar, "value": workspaceMountPath(workspace)})
	}
	userEnv, err := harness.UserEnv(hc.Env)
	if err != nil {
		return nil, err
	}
	env = append(env, userEnv...)
	if len(env) > 0 {
		container["env"] = env
	}
	var mounts []any
	if workspace != nil {
		// StatefulSet semantics: the mount names the claim template, and agent-sandbox
		// creates the PVC (<name>-<sandbox>) and injects the volume. The PVC belongs to the
		// Sandbox object, so it survives operatingMode=Suspended and goes with the agent.
		mounts = append(mounts, map[string]any{jsonKeyName: WorkspaceVolumeName, "mountPath": workspaceMountPath(workspace)})
	}
	if vendor {
		mounts = append(mounts, map[string]any{jsonKeyName: egressCAVolume, "mountPath": EgressCAMountDir, "readOnly": true})
	}
	if len(mounts) > 0 {
		container["volumeMounts"] = mounts
	}

	containers := []any{container}
	if hc.Bridge != nil {
		containers = append(containers, bridgeContainer(hc, env, container["volumeMounts"]))
	}
	podSpec := map[string]any{
		"containers":                   containers,
		"automountServiceAccountToken": false,
		// Agent Runtime Contract ARC-19: a harness runs as a non-root user (its image's numeric
		// USER; the kubelet refuses a root or non-numeric one).
		"securityContext": map[string]any{
			"runAsNonRoot":   true,
			"seccompProfile": map[string]any{jsonKeyType: "RuntimeDefault"},
		},
	}
	if class := ma.Spec.Sandbox.Runtime; class != "" && class != sandboxRuntimeRunc {
		podSpec["runtimeClassName"] = class
	}
	if vendor {
		// No sidecar: the egress gateway is the guardian, in its own pod. The sandbox gets the
		// CA's certificate only; its key stays with the gateway.
		podSpec["volumes"] = []any{map[string]any{jsonKeyName: egressCAVolume, "configMap": map[string]any{
			jsonKeyName: guardian.Vendor.CACertConfigMap}}}
	} else if guardian != nil {
		if err := applyGuardian(podSpec, guardian); err != nil {
			return nil, fmt.Errorf("applying guardian sidecar: %w", err)
		}
	}
	if gates {
		if err := applyGates(podSpec, container, guardian.Gates); err != nil {
			return nil, err
		}
	}

	podTemplate := map[string]any{"spec": podSpec}
	if guardian != nil && !vendor {
		// Stamps the SAME label the ManagedAgent defaulting webhook already sets on the
		// ManagedAgent object itself (internal/webhook/v1beta1/managedagent_webhook.go) —
		// previously write-only there (no pod-mutating webhook has ever actually read it;
		// guardian injection happens directly above via applyGuardian, not a webhook). Now
		// doubles as the real, live pod-level identity the M18/D15 approvals NetworkPolicy
		// (charts/agent-idp/templates/approvals/networkpolicy.yaml) selects on: guardian
		// sidecars live in arbitrary tenant namespaces, so restricting that ingress rule to
		// a namespace (this package's own namespaceIngressRule helper) can't work the way it
		// does for this chart's own control-plane services — a label matched across ALL
		// namespaces is the only selector that generalizes.
		podTemplate["metadata"] = map[string]any{
			"labels": map[string]any{platformv1beta1.LabelInjectGuardian: "true"},
		}
	}
	if ma.Spec.Sandbox.Hibernation == platformv1beta1.SandboxHibernationSnapshot {
		// The namespace's PodSnapshotPolicy selects on it (podsnapshot.go).
		metadata, _ := podTemplate["metadata"].(map[string]any)
		if metadata == nil {
			metadata = map[string]any{"labels": map[string]any{}}
			podTemplate["metadata"] = metadata
		}
		metadata["labels"].(map[string]any)[SnapshotLabel] = "true"
	}

	spec := map[string]any{
		"podTemplate":   podTemplate,
		"service":       true,
		"networkPolicy": BuildNetworkPolicy(agentNamespace, kagentNamespace, systemNamespace, systemIngress, tools),
	}
	if workspace != nil {
		spec["volumeClaimTemplates"] = []any{workspaceClaim(workspace)}
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SandboxTemplateGVK)
	u.SetName(TemplateName(ma))
	u.SetNamespace(ma.Namespace)
	u.SetLabels(map[string]string{platformv1beta1.LabelAgent: ma.Name})
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building SandboxTemplate spec: %w", err)
	}
	return u, nil
}

// bridgeContainerName is the container that serves the Agent Runtime Contract for a harness
// whose own container speaks another protocol (HarnessClass spec.bridge).
const bridgeContainerName = "arc-bridge"

// bridgeContainer is a class's bridge: the platform's environment the harness container gets (it
// calls the model and the tools on the harness's behalf, and keeps its tasks in the workspace,
// mounted the same way), and ARC_PORT, the class's a2aPort, which it serves the contract on.
func bridgeContainer(hc harness.Container, env []any, mounts any) map[string]any {
	c := map[string]any{
		jsonKeyName: bridgeContainerName,
		"image":     hc.Bridge.Image,
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
		"env": append(append([]any{}, env...), map[string]any{jsonKeyName: "ARC_PORT", "value": strconv.Itoa(int(hc.Port))}),
	}
	if len(hc.Bridge.Command) > 0 {
		c["command"] = stringsToAny(hc.Bridge.Command)
	}
	if len(hc.Bridge.Args) > 0 {
		c["args"] = stringsToAny(hc.Bridge.Args)
	}
	if mounts != nil {
		c["volumeMounts"] = mounts
	}
	return c
}

// sandboxRuntimeRunc matches ManagedAgent.spec.sandbox.runtime's "runc" enum value — the
// one RuntimeClass this adapter treats as "the cluster default", omitting
// podTemplate.spec.runtimeClassName rather than naming a RuntimeClass object that may not
// exist (kind has no built-in "runc" RuntimeClass; the field is simply optional for it).
const sandboxRuntimeRunc = "runc"

// BuildWarmPool renders the per-agent, zero-replica SandboxWarmPool backing the cold-start
// fallback path. Replicas=0 means every claim against it is inherently a fresh cold-create
// (nothing pre-warmed to adopt) — Recreate is still the correct updateStrategy so a
// template change (e.g. a new harness image after a ManagedAgent spec update) takes effect
// immediately rather than waiting for a replenish event that a zero-replica pool never has.
func BuildWarmPool(ma *platformv1beta1.ManagedAgent) (*unstructured.Unstructured, error) {
	spec := map[string]any{
		// 0 is the cold-start path; sandbox.warmReplicas (M5b) keeps that many sandboxes
		// pre-started so a per-session claim adopts one instead of starting a pod.
		"replicas":           int64(ma.Spec.Sandbox.WarmReplicas),
		"sandboxTemplateRef": map[string]any{jsonKeyName: TemplateName(ma)},
		"updateStrategy":     map[string]any{jsonKeyType: "Recreate"},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SandboxWarmPoolGVK)
	u.SetName(WarmPoolName(ma))
	u.SetNamespace(ma.Namespace)
	u.SetLabels(map[string]string{platformv1beta1.LabelAgent: ma.Name})
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building SandboxWarmPool spec: %w", err)
	}
	return u, nil
}

// stringsToAny converts a string slice to the []any unstructured content expects.
func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

// HarnessImage returns the image of a SandboxTemplate's harness container: the container
// named "harness", or the first one when none is. Empty when the template has no container.
func HarnessImage(template *unstructured.Unstructured) string {
	containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
	var first string
	for i, c := range containers {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		image, _ := m["image"].(string)
		if m[jsonKeyName] == harnessContainerName {
			return image
		}
		if i == 0 {
			first = image
		}
	}
	return first
}
