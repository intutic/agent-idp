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

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// Field index keys, registered once at manager startup (see SetupIndexers) and consumed by
// controllers that need to map an event on one kind to requests for another — e.g. a
// ModelPool status change enqueuing every ManagedAgent that references it, or an Argo
// Workflow status change enqueuing the ModelBuild that submitted it.
const (
	IndexManagedAgentByTenant    = "spec.tenantRef"
	IndexManagedAgentByModelPool = "spec.model.modelPoolRef"
	IndexModelBuildByWorkflowRef = "status.workflowRef"
	IndexAgentSessionByAgentRef  = "spec.agentRef"
	IndexToolBindingByAgentRef   = "spec.agentRef"
)

// SetupIndexers registers every field indexer the operator's controllers rely on. Must be
// called once, before any controller that consumes an index is set up with the manager.
func SetupIndexers(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &platformv1alpha1.ManagedAgent{}, IndexManagedAgentByTenant,
		func(obj client.Object) []string {
			ma := obj.(*platformv1alpha1.ManagedAgent)
			if ma.Spec.TenantRef == "" {
				return nil
			}
			return []string{ma.Spec.TenantRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1alpha1.ManagedAgent{}, IndexManagedAgentByModelPool,
		func(obj client.Object) []string {
			ma := obj.(*platformv1alpha1.ManagedAgent)
			if ma.Spec.Model.ModelPoolRef == "" {
				return nil
			}
			return []string{ma.Spec.Model.ModelPoolRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1alpha1.ModelBuild{}, IndexModelBuildByWorkflowRef,
		func(obj client.Object) []string {
			mb := obj.(*platformv1alpha1.ModelBuild)
			if mb.Status.WorkflowRef == "" {
				return nil
			}
			return []string{mb.Status.WorkflowRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1alpha1.AgentSession{}, IndexAgentSessionByAgentRef,
		func(obj client.Object) []string {
			as := obj.(*platformv1alpha1.AgentSession)
			if as.Spec.AgentRef == "" {
				return nil
			}
			return []string{as.Spec.AgentRef}
		}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &platformv1alpha1.ToolBinding{}, IndexToolBindingByAgentRef,
		func(obj client.Object) []string {
			tb := obj.(*platformv1alpha1.ToolBinding)
			if tb.Spec.AgentRef == "" {
				return nil
			}
			return []string{tb.Spec.AgentRef}
		}); err != nil {
		return err
	}

	return nil
}
