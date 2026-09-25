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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ClaimReady reads the Ready condition off a live SandboxClaim.
func ClaimReady(u *unstructured.Unstructured) (bool, string) {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return false, "no status.conditions found"
	}
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok || cm[jsonKeyType] != conditionReady {
			continue
		}
		status, _ := cm[jsonKeyStatus].(string)
		message, _ := cm["message"].(string)
		return status == string(metav1.ConditionTrue), message
	}
	return false, "Ready condition not present"
}

// ClaimSandboxName reads status.sandbox.name off a live SandboxClaim — the name of the
// Sandbox object it adopted or cold-created, once known.
func ClaimSandboxName(u *unstructured.Unstructured) (string, bool) {
	name, found, err := unstructured.NestedString(u.Object, "status", "sandbox", "name")
	if err != nil || !found || name == "" {
		return "", false
	}
	return name, true
}

// SandboxServiceFQDN reads status.serviceFQDN off a live Sandbox — the in-cluster address
// this adapter's caller invokes directly (there is no A2A gateway in front of a sandboxed
// harness; unlike kagent-routed agents, it is invoked on its own headless Service).
func SandboxServiceFQDN(u *unstructured.Unstructured) (string, bool) {
	fqdn, found, err := unstructured.NestedString(u.Object, "status", "serviceFQDN")
	if err != nil || !found || fqdn == "" {
		return "", false
	}
	return fqdn, true
}

// Sandbox.spec.operatingMode values (agent-sandbox v1beta1).
const (
	OperatingModeRunning   = "Running"
	OperatingModeSuspended = "Suspended"
)

// SandboxOperatingMode reads spec.operatingMode off a live Sandbox; unset reads as Running,
// the API default.
func SandboxOperatingMode(u *unstructured.Unstructured) string {
	mode, found, err := unstructured.NestedString(u.Object, "spec", "operatingMode")
	if err != nil || !found || mode == "" {
		return OperatingModeRunning
	}
	return mode
}

// SandboxSuspendedSince reads when a live Sandbox's controller reported it Suspended (the
// Suspended condition's lastTransitionTime). false while it is not suspended, or before the
// controller has acted on operatingMode=Suspended.
func SandboxSuspendedSince(u *unstructured.Unstructured) (time.Time, bool) {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return time.Time{}, false
	}
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Suspended" || m["status"] != "True" {
			continue
		}
		raw, _ := m["lastTransitionTime"].(string)
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	}
	return time.Time{}, false
}

// BuildOperatingModePatch renders the partial Sandbox carrying only spec.operatingMode, for
// a server-side apply under the hibernation field manager: the claim controller owns the
// rest of the spec and, verified live on v0.5.5, leaves this field to whoever set it.
func BuildOperatingModePatch(namespace, sandboxName, mode string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SandboxGVK)
	u.SetName(sandboxName)
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedField(u.Object, mode, "spec", "operatingMode")
	return u
}

// BuildTTLPatch renders the minimal partial SandboxClaim carrying only
// spec.lifecycle.shutdownTime/shutdownPolicy, applied under a distinct field manager (see
// this package's BuildClaim doc) so bootstrapping or refreshing the deadline never
// conflicts with the main claim Apply's ownership of warmPoolRef/additionalPodMetadata.
func BuildTTLPatch(ma *platformv1beta1.ManagedAgent, shutdownTime time.Time) (*unstructured.Unstructured, error) {
	return BuildNamedTTLPatch(ma.Namespace, ClaimName(ma), shutdownTime)
}

// BuildNamedTTLPatch is BuildTTLPatch for any claim by name — the per-session claims of
// sandbox.scope=session refresh their deadline through it.
func BuildNamedTTLPatch(namespace, claimName string, shutdownTime time.Time) (*unstructured.Unstructured, error) {
	spec := map[string]any{
		"lifecycle": map[string]any{
			"shutdownTime":   shutdownTime.UTC().Format(time.RFC3339),
			"shutdownPolicy": "Delete",
		},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SandboxClaimGVK)
	u.SetName(claimName)
	u.SetNamespace(namespace)
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building SandboxClaim TTL patch: %w", err)
	}
	return u, nil
}

// ClaimShutdownTime reads spec.lifecycle.shutdownTime off a live SandboxClaim — the TTL
// deadline the operator bootstrapped (and, for session claims, refreshes). false when unset.
func ClaimShutdownTime(u *unstructured.Unstructured) (time.Time, bool, error) {
	raw, found, _ := unstructured.NestedString(u.Object, "spec", "lifecycle", "shutdownTime")
	if !found || raw == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("parsing shutdownTime %q: %w", raw, err)
	}
	return parsed, true, nil
}
