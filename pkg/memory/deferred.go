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

package memory

import (
	"context"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
)

// DeferredProvisioner implements Provisioner for a provider whose real integration hasn't
// landed yet (milvus: the CRD manages clusters, not collections; kaito-rag: minimal
// unstructured only). Every method returns ErrNotImplemented — never a panic, never a
// silent no-op — so the controller can map it to a real, visible Unknown condition rather
// than either crashing or reporting false success.
//
// kaito-rag stays deferred on evidence, not on effort: a live lane against KAITO v0.12.0
// (docs/lanes/live-gke-lanes.md) found that a RAGEngine declaring spec.embedding.remote comes
// up Ready and serves queries while silently embedding with a local model — the declared
// endpoint is never injected into the pod and never contacted. A MemoryBinding whose backend
// can substitute the embedder it was told to use, and report success, cannot be governed.
// Filed upstream as kaito-project/kaito#2365, which drew a fix PR (#2366) whose author
// found the deeper cause: the controller emits env names the RAG service never reads
// (EMBEDDING_TYPE vs EMBEDDING_SOURCE_TYPE, MODEL_ID vs LOCAL_EMBEDDING_MODEL_ID), so the
// declared embedder is ignored on the LOCAL path too. Revisit when both are fixed.
type DeferredProvisioner struct{}

var _ Provisioner = DeferredProvisioner{}

func (DeferredProvisioner) Provision(context.Context, *platformv1alpha1.MemoryClass, *platformv1alpha1.MemoryBinding) (ProvisionResult, error) {
	return ProvisionResult{}, ErrNotImplemented
}

func (DeferredProvisioner) Usage(context.Context, *platformv1alpha1.MemoryClass, *platformv1alpha1.MemoryBinding) (Usage, error) {
	return Usage{}, ErrNotImplemented
}

func (DeferredProvisioner) Deprovision(context.Context, *platformv1alpha1.MemoryClass, *platformv1alpha1.MemoryBinding) error {
	return ErrNotImplemented
}
