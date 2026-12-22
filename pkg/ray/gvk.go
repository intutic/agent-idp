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

// Package ray builds KubeRay RayService objects (ray.io/v1) as minimal
// unstructured.Unstructured values — never as typed structs from a generated KubeRay Go
// client — per the implementation plan's SSA-discipline decision (D5): a typed struct's
// zero-valued optional fields would serialize into our apply patch and claim ownership of
// fields KubeRay's own controller and defaulting manage, fighting it forever. See
// pkg/kagent's package doc for the identical rationale this mirrors.
//
// spec.serveConfigV2 is the one exception to "everything here is a Kubernetes-shaped
// map": it's a YAML-as-string field from Kubernetes' own perspective (verified against a
// live KubeRay v1.6.2 install, Aug 2026) — pkg/ray/serveconfig renders that string from
// typed Go structs, and this package treats the result as an opaque value, same as any
// other string field.
//
// GOTCHA (verified live): serveConfigV2 edits apply in place on every RayService
// reconcile — KubeRay's controller re-reads and re-applies it without touching the
// underlying RayCluster. spec.rayClusterConfig's worker group replica-count fields do
// NOT: KubeRay reads them once when the RayCluster is first created and never propagates
// a later change back onto an existing cluster. This is why ModelPoolAutoscaling's bounds
// are rendered into serveConfigV2 (deployment_config.autoscaling_config) too, and why the
// ModelPool reconciler sets them on the RayCluster itself.
package ray

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the KubeRay CRD API group.
const Group = "ray.io"

// Version is the storage/served version this adapter targets (v1.6.2 pin).
const Version = "v1"

// RayServiceGVK is the GVK for the one kind this adapter builds.
var RayServiceGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "RayService"}

// RayClusterGVK is what KubeRay makes of a RayService.
var RayClusterGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "RayCluster"}
