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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GKE Pod Snapshots (podsnapshot.gke.io/v1, GA in GKE 1.35.3-gke.1234000): a checkpoint of a
// GKE Sandbox (gVisor) pod's memory and root filesystem to Cloud Storage, restored into a
// later pod that matches. This is sandbox.hibernation=Snapshot's backend — the only
// memory-preserving restore on offer: containerd's CRI restore is being withdrawn and
// Kubernetes' pod-level checkpoint/restore (KEP-5823) is not yet alpha. The flow is the one
// agent-sandbox's own suspend/resume uses: a manual trigger checkpoints the running pod, the
// Sandbox is suspended once the snapshot is Ready, and resuming it recreates a pod that GKE
// restores from the newest Ready snapshot in the pod's group — here each Sandbox's own group,
// by the sandbox-name-hash label agent-sandbox stamps on its pods, so an agent can only ever
// wake into its own memory.
const PodSnapshotGroup = "podsnapshot.gke.io"

var (
	PodSnapshotPolicyGVK        = schema.GroupVersionKind{Group: PodSnapshotGroup, Version: "v1", Kind: "PodSnapshotPolicy"}
	PodSnapshotManualTriggerGVK = schema.GroupVersionKind{Group: PodSnapshotGroup, Version: "v1", Kind: "PodSnapshotManualTrigger"}
	PodSnapshotGVK              = schema.GroupVersionKind{Group: PodSnapshotGroup, Version: "v1", Kind: "PodSnapshot"}
)

const (
	// SnapshotLabel marks the pods of sandbox.hibernation=Snapshot agents; the namespace's
	// PodSnapshotPolicy selects on it, and nothing else falls under the policy.
	SnapshotLabel = "platform.agentidp.io/snapshot"
	// SandboxNameHashLabel is stamped by agent-sandbox on every Sandbox's pod, unique per
	// Sandbox: the snapshot grouping key.
	SandboxNameHashLabel = "agents.x-k8s.io/sandbox-name-hash"
	// ClaimUIDLabel is stamped by agent-sandbox on a claimed sandbox's pod: the claim's uid,
	// whether the claim cold-started its sandbox or adopted one from a warm pool.
	ClaimUIDLabel = "agents.x-k8s.io/claim-uid"
	// PodSnapshotPolicyName is the one policy per namespace the operator applies.
	PodSnapshotPolicyName = "agentidp-hibernation"
	// PodRestoredCondition is the pod condition GKE sets on a pod it restored from a snapshot.
	PodRestoredCondition corev1.PodConditionType = "PodRestored"
	// snapshotsPerSandbox bounds each Sandbox's retained snapshots (the newest Ready one is
	// what a resume restores; the other is the previous pause, for a failed newest).
	snapshotsPerSandbox = 2
)

// BuildPodSnapshotPolicy is the namespace's policy: manual triggers only, the pod keeps
// running while its checkpoint uploads (the operator suspends it once the snapshot is Ready),
// whole-pod snapshots grouped per Sandbox, stored under storageConfig (the chart's cluster-
// scoped PodSnapshotStorageConfig).
func BuildPodSnapshotPolicy(namespace, storageConfig string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(PodSnapshotPolicyGVK)
	u.SetNamespace(namespace)
	u.SetName(PodSnapshotPolicyName)
	u.Object["spec"] = map[string]any{
		"storageConfigName": storageConfig,
		"selector":          map[string]any{"matchLabels": map[string]any{SnapshotLabel: "true"}},
		"snapshotScope":     "whole-pod",
		"triggerConfig":     map[string]any{"type": "manual", "postCheckpoint": "resume"},
		"snapshotGroupingRules": map[string]any{
			"groupByLabelValue": map[string]any{
				"labels":               []any{SandboxNameHashLabel},
				"groupRetentionPolicy": map[string]any{"maxSnapshotCountPerGroup": int64(snapshotsPerSandbox)},
			},
		},
	}
	return u
}

// BuildManualTrigger checkpoints targetPod (a Sandbox's pod is named after the Sandbox).
func BuildManualTrigger(namespace, name, targetPod string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(PodSnapshotManualTriggerGVK)
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetLabels(labels)
	u.Object["spec"] = map[string]any{"targetPod": targetPod}
	return u
}

// TriggerSnapshotName is the PodSnapshot a trigger created (status.snapshotCreated.name), once
// it has.
func TriggerSnapshotName(u *unstructured.Unstructured) (string, bool) {
	name, found, err := unstructured.NestedString(u.Object, "status", "snapshotCreated", "name")
	return name, err == nil && found && name != ""
}

// PodSnapshotReady reports a PodSnapshot's Ready condition: only Ready snapshots are restored
// from, so suspending before it would wake from an older one, or cold.
func PodSnapshotReady(u *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" && m["status"] == "True" {
			return true
		}
	}
	return false
}

// PodRestored reports whether GKE restored pod from a snapshot. GKE reports nothing when it
// finds no matching snapshot and starts the pod fresh, so its absence is the only sign.
func PodRestored(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == PodRestoredCondition {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
