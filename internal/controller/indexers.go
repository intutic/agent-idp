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

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// Field index keys, registered once at manager startup (see SetupIndexers) and consumed by
// controllers that need to map an event on one kind to requests for another — e.g. a
// ModelPool status change enqueuing every ManagedAgent that references it, or an Argo
// Workflow status change enqueuing the ModelBuild that submitted it.
const (
	IndexManagedAgentByTenant    = "spec.tenantRef"
	IndexManagedAgentByModelPool = "spec.model.modelPoolRef"
	// IndexManagedAgentByHarnessClass keys an agent by the HarnessClass its harness.type names
	// (harness.ClassName), for agents that run one.
	IndexManagedAgentByHarnessClass = "spec.harness.class"
	IndexModelBuildByWorkflowRef    = "status.workflowRef"
	IndexAgentSessionByAgentRef     = "spec.agentRef"
	IndexToolBindingByAgentRef      = "spec.agentRef"
	IndexWorkspaceByTenantRef       = "spec.tenantRef"
	// IndexManagedAgentBySandboxClass keys an agent by the SandboxClass it names.
	IndexManagedAgentBySandboxClass = "spec.sandbox.className"
)

// SetupIndexers registers every field indexer the operator's controllers rely on. Must be
// called once, before any controller that consumes an index is set up with the manager.
func SetupIndexers(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &platformv1beta1.ManagedAgent{}, IndexManagedAgentByTenant,
		func(obj client.Object) []string {
			ma := obj.(*platformv1beta1.ManagedAgent)
			if ma.Spec.TenantRef == "" {
				return nil
			}
			return []string{ma.Spec.TenantRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.ManagedAgent{}, IndexManagedAgentByModelPool,
		func(obj client.Object) []string {
			ma := obj.(*platformv1beta1.ManagedAgent)
			if ma.Spec.Model.ModelPoolRef == "" {
				return nil
			}
			return []string{ma.Spec.Model.ModelPoolRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.ManagedAgent{}, IndexManagedAgentByHarnessClass,
		func(obj client.Object) []string {
			ma := obj.(*platformv1beta1.ManagedAgent)
			if !harness.UsesClass(ma.Spec.Harness.Type) {
				return nil
			}
			return []string{harness.ClassName(ma.Spec.Harness.Type)}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.ManagedAgent{}, IndexManagedAgentBySandboxClass,
		func(obj client.Object) []string {
			ma := obj.(*platformv1beta1.ManagedAgent)
			if ma.Spec.Sandbox.ClassName == "" {
				return nil
			}
			return []string{ma.Spec.Sandbox.ClassName}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.ModelBuild{}, IndexModelBuildByWorkflowRef,
		func(obj client.Object) []string {
			mb := obj.(*platformv1beta1.ModelBuild)
			if mb.Status.WorkflowRef == "" {
				return nil
			}
			return []string{mb.Status.WorkflowRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.AgentSession{}, IndexAgentSessionByAgentRef,
		func(obj client.Object) []string {
			as := obj.(*platformv1beta1.AgentSession)
			if as.Spec.AgentRef == "" {
				return nil
			}
			return []string{as.Spec.AgentRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1beta1.ToolBinding{}, IndexToolBindingByAgentRef,
		func(obj client.Object) []string {
			tb := obj.(*platformv1beta1.ToolBinding)
			if tb.Spec.AgentRef == "" {
				return nil
			}
			return []string{tb.Spec.AgentRef}
		}); err != nil {
		return err
	}

	// WorkspaceReconciler re-enqueues a Tenant's Workspaces when the Tenant's quotas change.
	if err := indexer.IndexField(ctx, &platformv1beta1.Workspace{}, IndexWorkspaceByTenantRef,
		func(obj client.Object) []string {
			ws := obj.(*platformv1beta1.Workspace)
			if ws.Spec.TenantRef == "" {
				return nil
			}
			return []string{ws.Spec.TenantRef}
		}); err != nil {
		return err
	}

	return nil
}
