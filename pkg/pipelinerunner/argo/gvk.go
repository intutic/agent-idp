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

// Package argo implements pipelinerunner.Runner by creating Argo Workflow custom
// resources directly (workflowTemplateRef + parameters) and watching status.phase — no
// Argo Server or Argo Events dependency, per the implementation plan's M10a design. Every
// object this package builds is a minimal unstructured.Unstructured (only the fields this
// adapter manages), never a typed struct from argoproj/argo-workflows — the same
// SSA-discipline rationale as pkg/kagent (see that package's doc): a typed Workflow
// struct's zero-valued optional fields would claim ownership of fields Argo's own
// controller and mutating webhook manage, fighting its defaulting forever. This also
// sidesteps the module-graph risk called out in the plan (typed argo-workflows/v4 client
// libraries pull in a large, fast-moving dependency tree that has previously fought
// controller-runtime's own transitive versions).
package argo

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the Argo Workflows CRD API group.
const Group = "argoproj.io"

// Version is the storage/served version this adapter targets (v4.1.1 pin).
const Version = "v1alpha1"

// GVKs for the kinds this adapter builds or reads.
var (
	WorkflowGVK                = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "Workflow"}
	WorkflowListGVK            = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "WorkflowList"}
	ClusterWorkflowTemplateGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "ClusterWorkflowTemplate"}
	WorkflowTemplateGVK        = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "WorkflowTemplate"}
)

// DefaultNamespace is where this adapter submits Workflow runs — the quota'd pipelines
// namespace from the implementation plan's D9 naming convention. A Reconciler field
// overrides this per the same pattern as SandboxReconciler.SystemNamespace.
const DefaultNamespace = "agentidp-pipelines"
