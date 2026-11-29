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

// Package kueue builds per-tenant Kueue ClusterQueue/LocalQueue objects (kueue.x-k8s.io)
// as minimal unstructured.Unstructured values — never typed structs from a generated
// Kueue Go client — per the same SSA-discipline rationale as pkg/ray and pkg/kagent (see
// pkg/ray/gvk.go's doc for the full reasoning this mirrors).
//
// M12e scope: Kueue governs Argo fine-tune Workflow pods only (per-tenant GPU/CPU quota,
// closing the previously-unenforced Tenant.spec.quotas.maxGPUs gap), never the
// ModelPool/RayService serving path — see charts/agent-idp/README.md's Kueue/Volcano
// section for why the two are deliberately kept apart.
package kueue

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the Kueue CRD API group.
const Group = "kueue.x-k8s.io"

// Version is the storage/served version this adapter targets (v0.19.1 pin — v1beta2 is
// current; v1beta1 examples in older docs are stale).
const Version = "v1beta2"

// ClusterQueueGVK/LocalQueueGVK are the GVKs for the two kinds this adapter builds.
var (
	ClusterQueueGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "ClusterQueue"}
	LocalQueueGVK   = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "LocalQueue"}
	// AdmissionCheckGVK and MultiKueueConfigGVK: a MultiKueue manager's admission check (controller
	// kueue.x-k8s.io/multikueue) and the config naming its worker clusters (M23j).
	AdmissionCheckGVK   = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "AdmissionCheck"}
	MultiKueueConfigGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "MultiKueueConfig"}
	// ManifestWorkGVK is OCM's ManifestWork, which carries a MultiKueue worker's queues to it.
	ManifestWorkGVK = schema.GroupVersionKind{Group: "work.open-cluster-management.io", Version: "v1", Kind: "ManifestWork"}
	// KarmadaPropagationPolicyGVK is Karmada's PropagationPolicy, which carries them to Karmada
	// members (the same kind pkg/fleet places agents with).
	KarmadaPropagationPolicyGVK = schema.GroupVersionKind{Group: "policy.karmada.io", Version: "v1alpha1", Kind: "PropagationPolicy"}
)
