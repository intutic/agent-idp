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

// Package pipelinerunner defines the PipelineRunner interface and its registry. The
// concrete implementation (M10a) submits Argo Workflow CRs directly — workflowTemplateRef
// + parameters, created via the typed clientset or controller-runtime with the Argo scheme
// registered — and watches status.phase; no Argo Server or Argo Events dependency for the
// MVP.
package pipelinerunner

import "context"

// Phase is a pipeline run's coarse-grained status, independent of the underlying engine.
type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
)

// RunRef identifies one submitted pipeline run.
type RunRef struct {
	// Name is the underlying engine's run identifier (e.g. an Argo Workflow name).
	Name string
	// Namespace is the underlying engine's run namespace.
	Namespace string
}

// OwnerRef identifies the object that requested a pipeline run (a ModelArtifact or
// ModelBuild today). The Argo implementation stamps it as platform.agentidp.io/owner-{kind,
// namespace,name} labels on the submitted Workflow rather than a Kubernetes ownerReference:
// runs execute in a shared pipelines namespace (see D9), which can differ from the owner's
// own namespace, and ownerReferences don't support cross-namespace ownership/GC.
type OwnerRef struct {
	Kind      string
	Namespace string
	Name      string
	// UID pins the run to this exact owner object (platform.agentidp.io/owner-uid): an owner
	// deleted and created again under the same name must not adopt its predecessor's run, and
	// with it that run's results (a ModelArtifact would inherit another source's checksum and
	// licence verdict). Empty matches by kind, namespace and name alone.
	UID string
}

// SubmitOptions carries submission-time concerns that aren't run parameters or ownership
// attribution — kept as its own struct (M12e's first field) rather than growing Submit's
// argument list further, following this repo's convention of DI-struct-over-more-params
// once a function has more than a couple of caller-supplied knobs (see pkg/ray.Options).
type SubmitOptions struct {
	// QueueName, when non-empty, is set as the kueue.x-k8s.io/queue-name label on every
	// pod of the submitted run (the Argo implementation sets it on spec.podMetadata —
	// Kueue's plain-Pod integration, not a native Workflow integration; see
	// charts/agent-idp/README.md's Kueue/Volcano section). Empty means the run is
	// unlabeled and therefore unmanaged by Kueue admission.
	QueueName string
}

// Runner implements pipeline submission/status/cancellation against one workflow engine
// (LLD §3's PipelineRunner interface).
type Runner interface {
	// Submit starts a run of the named template (a WorkflowTemplate/ClusterWorkflowTemplate
	// name for the Argo implementation) with the given parameters, attributing it to owner.
	Submit(ctx context.Context, templateRef string, params map[string]string, owner OwnerRef, opts SubmitOptions) (RunRef, error)

	// FindByOwner returns the most recently submitted run attributed to owner, if any. A
	// reconciler calls this before Submit on every pass so it never needs to persist the
	// returned RunRef itself to guard against resubmission — the run's own owner labels
	// (or equivalent engine-native attribution) are the source of truth for "does a run
	// already exist for this object". Returns found=false, not an error, when none exists.
	FindByOwner(ctx context.Context, owner OwnerRef) (ref RunRef, found bool, err error)

	// Status returns the current phase and a human-readable message for ref.
	Status(ctx context.Context, ref RunRef) (Phase, string, error)

	// Outputs returns ref's output parameters once it has reached a terminal phase.
	// Returns an empty map, not an error, for a run that produced none.
	Outputs(ctx context.Context, ref RunRef) (map[string]string, error)

	// Cancel requests termination of ref. Idempotent.
	Cancel(ctx context.Context, ref RunRef) error
}

// Factory constructs a Runner implementation.
type Factory func() Runner

var registry = map[string]Factory{}

// Register adds a Runner factory under name. Call from cmd/main.go during startup — never
// from a package init().
func Register(name string, f Factory) {
	registry[name] = f
}

// Get looks up a registered Runner factory by name.
func Get(name string) (Factory, bool) {
	f, ok := registry[name]
	return f, ok
}
