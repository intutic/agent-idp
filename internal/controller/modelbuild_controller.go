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
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/job"
)

// ModelBuildReconciler reconciles a ModelBuild object: submits spec.pipelineRef (a
// caller-chosen WorkflowTemplate/ClusterWorkflowTemplate — unlike ModelArtifact's fixed
// onboarding template, a build's shape varies by spec.method), translates run status into
// TrainingComplete, and (M10b) publishes spec.exports as new ModelArtifacts once the build
// succeeds — see publishExports's doc for why this reads spec.exports directly rather than
// any pipeline output. M12e additionally resolves a Kueue queue name for the submitted
// run — see submitQueueName's doc.
type ModelBuildReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Runner submits/polls/cancels the build pipeline. Nil disables pipeline
	// reconciliation entirely (finalizer add/remove only) — see ModelArtifactReconciler's
	// doc for the pattern this mirrors.
	Runner pipelinerunner.Runner

	// KueueEnabled/DefaultKueueQueue mirror TenantReconciler's identically-named fields —
	// same optional-facet posture (KueueEnabled=false is a no-op, not an error).
	KueueEnabled      bool
	DefaultKueueQueue string

	// Bucket is the object store bucket the export pipeline publishes to (the chart's
	// objectStore.bucket); empty means "models".
	Bucket string

	// Kubeflow builds the runner for a build on a kubeflow-pipelines PipelineClass; nil uses
	// KubeflowRunner.
	Kubeflow func(*platformv1beta1.PipelineClassKubeflow) pipelinerunner.Runner
}

// runnerFor returns the runner for mb's pipeline class: Runner (the platform's Argo) when it
// names none or an argo-workflows class. A nil runner with a reason means the build waits for its
// class; with ready false, a class that is not Ready still gets a runner (deletion cancels anyway).
func (r *ModelBuildReconciler) runnerFor(ctx context.Context, mb *platformv1beta1.ModelBuild, ready bool) (
	pipelinerunner.Runner, string, string, error) {
	name := mb.Spec.PipelineClassName
	if name == "" {
		return r.Runner, "", "", nil
	}
	class := &platformv1beta1.PipelineClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "PipelineClassNotFound", fmt.Sprintf("PipelineClass %q does not exist", name), nil
		}
		return nil, "", "", err
	}
	// A kueue-job build is a Job here: cancelling it needs no engine, so deletion never waits for one.
	localRun := !mb.DeletionTimestamp.IsZero() && class.Spec.Provider == platformv1beta1.PipelineProviderKueueJob
	if ready && !localRun {
		if c := meta.FindStatusCondition(class.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue {
			msg := fmt.Sprintf("PipelineClass %q is not Ready", name)
			if c != nil && c.Message != "" {
				msg += ": " + c.Message
			}
			return nil, "PipelineClassNotReady", msg, nil
		}
	}
	if class.Spec.Provider == platformv1beta1.PipelineProviderKueueJob && class.Spec.KueueJob != nil {
		return &job.Runner{Client: r.Client, Class: class.Spec.KueueJob}, "", "", nil
	}
	if class.Spec.Provider == platformv1beta1.PipelineProviderKubeflow && class.Spec.KubeflowPipelines != nil {
		if r.Kubeflow != nil {
			return r.Kubeflow(class.Spec.KubeflowPipelines), "", "", nil
		}
		return KubeflowRunner(class.Spec.KubeflowPipelines), "", "", nil
	}
	return r.Runner, "", "", nil
}

func (r *ModelBuildReconciler) bucket() string {
	if r.Bucket != "" {
		return r.Bucket
	}
	return defaultObjectStoreBucket
}

// ownerKindModelBuild is the pipelinerunner.OwnerRef.Kind this reconciler stamps on every
// run it submits.
const ownerKindModelBuild = "ModelBuild"

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds,verbs=get;list;watch;create;update;patch;delete
// A kueue-job class's builds are Jobs (pkg/pipelinerunner/job), read uncached.
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;create;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelineclasses,verbs=get;list;watch

// Reconcile drives mb toward TrainingComplete via the configured pipeline Runner.
func (r *ModelBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	mb := &platformv1beta1.ModelBuild{}
	if err := r.Get(ctx, req.NamespacedName, mb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !mb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, mb)
	}

	if !controllerutil.ContainsFinalizer(mb, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(mb, platformv1beta1.Finalizer)
		if err := r.Update(ctx, mb); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if runFinished(mb.Status.Conditions, platformv1beta1.ConditionTrainingComplete, mb.Generation, "BuildSucceeded", "BuildFailed") {
		return ctrl.Result{}, nil
	}
	runner, reason, msg, err := r.runnerFor(ctx, mb, true)
	if err != nil {
		return ctrl.Result{}, err
	}
	if runner == nil {
		if reason == "" {
			return ctrl.Result{}, nil
		}
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionFalse, reason, msg)
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	}

	// The build stopped waiting for its class: drop the condition that said so.
	if c := meta.FindStatusCondition(mb.Status.Conditions, platformv1beta1.ConditionTrainingComplete); c != nil &&
		(c.Reason == "PipelineClassNotFound" || c.Reason == "PipelineClassNotReady") {
		meta.RemoveStatusCondition(&mb.Status.Conditions, platformv1beta1.ConditionTrainingComplete)
	}

	owner := r.owner(mb)
	ref, found, err := runner.FindByOwner(ctx, owner)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return r.submit(ctx, mb, runner, owner)
	}
	mb.Status.WorkflowRef = ref.Name

	phase, message, err := runner.Status(ctx, ref)
	if err != nil {
		return ctrl.Result{}, err
	}

	switch phase {
	case pipelinerunner.PhasePending, pipelinerunner.PhaseRunning:
		mb.Status.Phase = platformv1beta1.PhaseProvisioning
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	case pipelinerunner.PhaseFailed:
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionFalse, "BuildFailed", message)
		mb.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, mb)
	default: // PhaseSucceeded
		refs, err := r.publishExports(ctx, mb)
		if err != nil {
			return ctrl.Result{}, err
		}
		mb.Status.ExportedArtifactRefs = refs
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionTrue, "BuildSucceeded", "")
		mb.Status.Phase = platformv1beta1.PhaseReady
		return ctrl.Result{}, r.Status().Update(ctx, mb)
	}
}

// publishExports creates one ModelArtifact per spec.exports entry, owned by mb, once a
// build succeeds. Idempotent via status.exportedArtifactRefs: once populated, returned
// as-is rather than re-created on a later reconcile (e.g. a generic resync) — deterministic
// per-index naming plus IgnoreAlreadyExists on Create would make a re-run safe anyway, but
// skipping the API calls entirely is cheaper and keeps this a one-time action, matching
// spec.exports' own immutable-once-declared nature.
//
// Reads mb.Spec.Exports directly rather than any pipeline output: unlike ModelArtifact's
// onboarding run (which reports what it actually observed — a real checksum, a real
// detected license), aidp-finetune-export-publish's stub lane has nothing more to report
// than "succeeded or not" (see that template's doc) — a real M12 pipeline able to fail or
// substitute individual exports would need to report that back via outputs instead of this
// blindly trusting spec.
func (r *ModelBuildReconciler) publishExports(ctx context.Context, mb *platformv1beta1.ModelBuild) ([]string, error) {
	if len(mb.Status.ExportedArtifactRefs) > 0 {
		return mb.Status.ExportedArtifactRefs, nil
	}

	refs := make([]string, 0, len(mb.Spec.Exports))
	for i, export := range mb.Spec.Exports {
		artifact := &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-export-%d", mb.Name, i),
				Namespace: mb.Namespace,
			},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source: platformv1beta1.SourceRef{
					Type: "s3",
					Ref:  fmt.Sprintf("s3://%s/%s/export-%d", r.bucket(), exportPrefix(mb), i),
				},
				Format:       export.Format,
				Quantization: quantizationForExportFormat(export.Format),
				// provenance.sha256 deliberately left unset: this artifact was just
				// produced, not fetched against a pre-known expected checksum, so
				// ModelArtifactReconciler's trust-on-first-use path (spec.provenance.sha256
				// == "") is exactly the right behavior, not a gap.
			},
		}
		if err := controllerutil.SetControllerReference(mb, artifact, r.Scheme); err != nil {
			return nil, fmt.Errorf("setting owner reference on %s: %w", artifact.Name, err)
		}
		if err := r.Create(ctx, artifact); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("creating ModelArtifact %s: %w", artifact.Name, err)
		}
		refs = append(refs, artifact.Name)
	}
	return refs, nil
}

// quantizationForExportFormat maps a ModelBuildExport's format to ModelArtifactSpec's
// quantization enum. Only "gguf" has a corresponding enum value (a quantization METHOD
// category, not a specific bit-depth) — ModelBuildExport.Quant's finer-grained label (e.g.
// "Q4_K_M") has no home on ModelArtifactSpec yet and is intentionally dropped here; a real
// M12 pipeline may need a dedicated field for it.
func quantizationForExportFormat(format string) string {
	if format == "gguf" {
		return "gguf"
	}
	return "none"
}

func (r *ModelBuildReconciler) owner(mb *platformv1beta1.ModelBuild) pipelinerunner.OwnerRef {
	return pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: mb.Namespace, Name: mb.Name, UID: string(mb.UID)}
}

// submitQueueName resolves which Kueue queue (if any) mb's fine-tune Workflow pods should
// be labeled with (M12e). Empty (unmanaged by Kueue) when KueueEnabled is false. Otherwise
// mirrors internal/webhook/v1beta1/managedagent_webhook.go's inferTenantFromWorkspace:
// exactly one Workspace bound to mb.Namespace resolves that Workspace's tenantRef to
// pkgkueue.QueueName(tenantRef) (TenantReconciler's per-tenant ClusterQueue/LocalQueue —
// see tenant_controller.go); anything ambiguous (no Workspace, more than one, or an unset
// tenantRef) falls back to r.DefaultKueueQueue rather than erroring the build — an
// unresolved tenant is not a reason to block a fine-tune run, just to not scope its quota.
func (r *ModelBuildReconciler) submitQueueName(ctx context.Context, mb *platformv1beta1.ModelBuild) string {
	if !r.KueueEnabled {
		return ""
	}
	if tenant := r.buildTenant(ctx, mb); tenant != "" {
		return pkgkueue.QueueName(tenant)
	}
	return r.DefaultKueueQueue
}

// buildTenant is the tenant of the one Workspace in mb's namespace, or "".
func (r *ModelBuildReconciler) buildTenant(ctx context.Context, mb *platformv1beta1.ModelBuild) string {
	var workspaces platformv1beta1.WorkspaceList
	if err := r.List(ctx, &workspaces, client.InNamespace(mb.Namespace)); err != nil {
		return ""
	}
	if len(workspaces.Items) != 1 {
		return ""
	}
	return workspaces.Items[0].Spec.TenantRef
}

// reasonUnsupportedPipeline is a build's TrainingComplete reason when its spec does not fit its
// kueue-job class: a pipeline the class does not run, an openrl build on a pipeline without an
// rlServer (or another build on one with it), or a MultiKueue build with no tenant to queue it for.
const reasonUnsupportedPipeline = "UnsupportedPipeline"

// submitQueue is the Kueue queue a build's run is labelled with (submitQueueName), and for a build
// on a kueue-job class, why the class cannot run it. A MultiKueue class queues its builds in their
// tenant's MultiKueue queue (tenant-<name>-mk), which carries the admission check that sends them
// to the fleet.
func (r *ModelBuildReconciler) submitQueue(ctx context.Context, mb *platformv1beta1.ModelBuild) (queue, refusal string, err error) {
	queue = r.submitQueueName(ctx, mb)
	if mb.Spec.PipelineClassName == "" {
		return queue, "", nil
	}
	class := &platformv1beta1.PipelineClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: mb.Spec.PipelineClassName}, class); err != nil {
		return "", "", err
	}
	k := class.Spec.KueueJob
	if class.Spec.Provider != platformv1beta1.PipelineProviderKueueJob || k == nil {
		return queue, "", nil
	}
	i := slices.IndexFunc(k.Pipelines, func(p platformv1beta1.KueueJobPipeline) bool { return p.Name == mb.Spec.PipelineRef })
	switch {
	case i < 0:
		return "", fmt.Sprintf("PipelineClass %s runs no pipeline %q", class.Name, mb.Spec.PipelineRef), nil
	case mb.Spec.RL != nil && k.Pipelines[i].RLServer == nil:
		return "", fmt.Sprintf("pipeline %q of PipelineClass %s has no rlServer, which an openrl build runs its loop against", mb.Spec.PipelineRef, class.Name), nil
	case mb.Spec.RL == nil && k.Pipelines[i].RLServer != nil:
		return "", fmt.Sprintf("pipeline %q of PipelineClass %s is an openrl pipeline (rlServer): only an openrl build (spec.rl) runs on it", mb.Spec.PipelineRef, class.Name), nil
	}
	if !k.MultiKueue {
		return queue, "", nil
	}
	tenant := r.buildTenant(ctx, mb)
	if tenant == "" {
		return "", fmt.Sprintf("PipelineClass %s sends builds to the fleet in their tenant's MultiKueue queue, and namespace %s names no tenant: bind it with a Workspace", class.Name, mb.Namespace), nil
	}
	return pkgkueue.MultiKueueQueueName(tenant), "", nil
}

func (r *ModelBuildReconciler) submit(
	ctx context.Context, mb *platformv1beta1.ModelBuild, runner pipelinerunner.Runner, owner pipelinerunner.OwnerRef,
) (ctrl.Result, error) {
	base := &platformv1beta1.ModelArtifact{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mb.Namespace, Name: mb.Spec.Base.ArtifactRef}, base); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// A dangling base is the author's to fix, not a failed build: report it and look again.
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionFalse, reasonBaseArtifactNotFound,
			fmt.Sprintf("base ModelArtifact %q not found in namespace %s", mb.Spec.Base.ArtifactRef, mb.Namespace))
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	}
	params := map[string]string{
		"method":            mb.Spec.Method,
		"base-artifact-ref": mb.Spec.Base.ArtifactRef,
		// Where the run publishes export i: s3://<bucket>/<export-prefix>/export-<i> — the same
		// prefix publishExports points the exported ModelArtifacts at.
		"export-prefix": exportPrefix(mb),
		"export-count":  fmt.Sprint(len(mb.Spec.Exports)),
		// The real fine-tune template (aidp-finetune-unsloth-real) trains from the base
		// artifact's source — a Hugging Face repo id — and uploads its adapter to
		// <s3-prefix>/<adapter-name>/, which is export 0's location above.
		"base-model":   base.Spec.Source.Ref,
		"adapter-name": "export-0",
		"s3-prefix":    exportPrefix(mb),
	}
	if mb.Spec.Dataset != nil {
		params["dataset-type"] = mb.Spec.Dataset.Type
		params["dataset-ref"] = mb.Spec.Dataset.Ref
	}
	if rl := mb.Spec.RL; rl != nil {
		// OpenRL downloads its base itself, from Hugging Face.
		if base.Spec.Source.Type != "huggingface" {
			setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
				metav1.ConditionFalse, "UnsupportedBase", fmt.Sprintf("an openrl build trains a Hugging Face base; ModelArtifact %s is %s",
					base.Name, base.Spec.Source.Type))
			mb.Status.Phase = platformv1beta1.PhaseFailed
			return ctrl.Result{}, r.Status().Update(ctx, mb)
		}
		params["rl-image"] = rl.Image
		params["rl-command"] = shellQuote(append(slices.Clone(rl.Command), rl.Args...))
	}

	queue, refusal, err := r.submitQueue(ctx, mb)
	if err != nil {
		return ctrl.Result{}, err
	}
	if refusal != "" {
		// The build's spec does not fit its class: final until the spec changes.
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionFalse, reasonUnsupportedPipeline, refusal)
		mb.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, mb)
	}
	opts := pipelinerunner.SubmitOptions{QueueName: queue}
	ref, err := runner.Submit(ctx, mb.Spec.PipelineRef, params, owner, opts)
	if err != nil {
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionTrainingComplete,
			metav1.ConditionFalse, "SubmitFailed", err.Error())
		mb.Status.Phase = platformv1beta1.PhaseFailed
		_ = r.Status().Update(ctx, mb)
		return ctrl.Result{}, err
	}
	mb.Status.WorkflowRef = ref.Name
	mb.Status.Phase = platformv1beta1.PhaseProvisioning
	if err := r.Status().Update(ctx, mb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
}

func (r *ModelBuildReconciler) reconcileDelete(
	ctx context.Context, mb *platformv1beta1.ModelBuild,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(mb, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	// On a class's engine the run is not a Kubernetes object nothing else collects: keep the
	// finalizer and retry until it is cancelled, while the class is Ready (its engine answers). A
	// class that is not Ready, or gone, has no engine to reach; the class itself is kept while
	// builds name it (PipelineClassReconciler).
	runner, reason, _, err := r.runnerFor(ctx, mb, mb.Spec.PipelineClassName != "")
	if err != nil {
		return ctrl.Result{}, err
	}
	if runner != nil {
		ref, found, err := runner.FindByOwner(ctx, r.owner(mb))
		if err == nil && found {
			err = runner.Cancel(ctx, ref)
		}
		if err != nil && mb.Spec.PipelineClassName != "" {
			logf.FromContext(ctx).Error(err, "Could not cancel ModelBuild run, retrying", "class", mb.Spec.PipelineClassName)
			return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
		}
	} else if reason != "" {
		logf.FromContext(ctx).Info("Removed ModelBuild without cancelling its run: its class has no engine to reach",
			"class", mb.Spec.PipelineClassName, "reason", reason)
	}

	controllerutil.RemoveFinalizer(mb, platformv1beta1.Finalizer)
	if err := r.Update(ctx, mb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ModelBuild{}).
		Named("modelbuild").
		Complete(r)
}

// reasonBaseArtifactNotFound is TrainingComplete's reason while spec.base.artifactRef names
// no ModelArtifact in the build's namespace.
const reasonBaseArtifactNotFound = "BaseArtifactNotFound"

// exportPrefix is the model-store prefix (under the models bucket) a build's exports are
// published to, agreed between the pipeline parameters and the exported ModelArtifacts.
func exportPrefix(mb *platformv1beta1.ModelBuild) string {
	return fmt.Sprintf("builds/%s/%s", mb.Namespace, mb.Name)
}

// shellQuote joins argv into one sh -c command line, each word single-quoted.
func shellQuote(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
	}
	return strings.Join(words, " ")
}
