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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/agentworkflow"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
)

// agentWorkflowRequeueInterval is how often an in-flight AgentWorkflow's underlying Argo
// Workflow is re-polled — there is no watch on Argo's own Workflow objects (matching every
// other pipelinerunner consumer's convention, e.g. modelArtifactRequeueInterval), so this
// poll is what notices step/gate progress. An owned ApprovalRequest's own status changes
// DO trigger an immediate reconcile via .Owns() below (see SetupWithManager) — this interval
// is only the fallback for everything else (Argo's own node progress).
const agentWorkflowRequeueInterval = 5 * time.Second

// ownerKindAgentWorkflow is the pipelinerunner.OwnerRef.Kind this reconciler stamps on (and
// looks its Workflow up by) — matches pkg/agentworkflow.Compile's own LabelOwnerKind value.
const ownerKindAgentWorkflow = "AgentWorkflow"

// agentWorkflowApprovalDefaultTTLSeconds mirrors ApprovalPolicySpec.TTLSeconds' own CRD
// default — used when a step's approvalGate.policyRef doesn't resolve (deleted after the
// gate was already reached) or leaves ttlSeconds unset, matching
// ApprovalRequestReconciler.resolveMinApprovals' own "fail open to the safest default, never
// a zero value" precedent for exactly the same kind of dangling-ref situation.
const agentWorkflowApprovalDefaultTTLSeconds = 3600

// AgentWorkflow step status phase values — see AgentWorkflowStepStatus.Phase's own doc for
// the full vocabulary. Local consts (like conditionApprovalDecided elsewhere) since nothing
// outside this controller reads them.
const (
	stepPhasePending          = "Pending"
	stepPhaseAwaitingApproval = "AwaitingApproval"
	stepPhaseRunning          = "Running"
	stepPhaseSucceeded        = "Succeeded"
	stepPhaseFailed           = "Failed"
	stepPhaseSkipped          = "Skipped"
)

// conditionAgentWorkflowSubmitted is this controller's one condition beyond status.phase
// itself (which already mirrors the underlying Workflow's pipelinerunner.Phase) — True once
// the Workflow has been submitted at all, False only on a Compile/SubmitInline failure.
const conditionAgentWorkflowSubmitted = "Submitted"

// approvalGateTaskSuffix names an approval-gated step's inserted suspend DAG task, matching
// pkg/agentworkflow's own unexported approvalGateTaskName exactly (duplicated as a plain
// string op rather than exported cross-package: the compiler's own task-naming scheme is an
// implementation detail this controller only needs to read back, not the wider contract
// TaskID's own doc describes).
const approvalGateTaskSuffix = "-approval"

// AgentWorkflowReconciler reconciles an AgentWorkflow: compiles+submits it (once, via
// pkg/agentworkflow.Compile + Runner.SubmitInline), then on every poll mirrors each step's
// own Argo DAG node into status.steps, creates an ApprovalRequest the moment a step's
// approval-gate suspend node is observed genuinely suspended, and resumes/cancels the
// underlying Workflow once that request reaches a terminal phase — see the M19 plan's own
// "compiles to Argo suspend nodes... controller observes suspend-running -> creates
// ApprovalRequest... approve resumes, deny/expire cancels" contract.
type AgentWorkflowReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Runner submits/polls/resumes/cancels the compiled Workflow. The CONCRETE Argo type,
	// not the generic pipelinerunner.Runner interface: SubmitInline/Resume/Nodes are Argo-
	// specific extensions (M19.3/M19.4) an AgentWorkflow's fully-inline, per-instance DAG
	// shape needs and the generic interface (built for ModelBuild/ModelArtifact's single
	// fixed-template case) doesn't carry. Nil disables reconciliation entirely
	// (finalizer add/remove only), matching ModelArtifactReconciler.Runner's own
	// optional-external-dependency convention.
	Runner *argo.Runner

	// UsageStore rolls each step's own AgentSession usage into status.costUSD. Nil degrades
	// costUSD to always-absent rather than a reconcile error, matching
	// AgentSessionReconciler.UsageStore's own nil-able convention.
	UsageStore UsageStore

	// A2ACallerImage/GatewayName/GatewayNamespace are passed straight through to
	// agentworkflow.CompileOptions — see that struct's own doc for why these are
	// operator/chart-level knobs, not spec fields.
	A2ACallerImage   string
	GatewayName      string
	GatewayNamespace string
	// GatewayAudience is the audience of the token each step presents to the gateway.
	GatewayAudience string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentworkflows,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentworkflows/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentworkflows/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalrequests,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=workflows,verbs=get;list;watch;create;update;patch;delete

func (r *AgentWorkflowReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	aw := &platformv1beta1.AgentWorkflow{}
	if err := r.Get(ctx, req.NamespacedName, aw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !aw.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, aw)
	}

	if !controllerutil.ContainsFinalizer(aw, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(aw, platformv1beta1.Finalizer)
		if err := r.Update(ctx, aw); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if r.Runner == nil {
		return ctrl.Result{}, nil
	}
	if runFinished(aw.Status.Conditions, conditionAgentWorkflowSubmitted, aw.Generation, "WorkflowSucceeded", "WorkflowFailed") {
		return ctrl.Result{}, nil
	}

	ref, found, err := r.findOwnedWorkflow(ctx, aw)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return r.submit(ctx, aw)
	}
	aw.Status.WorkflowRef = ref.Name

	if err := r.syncStatus(ctx, aw, ref); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.Status().Update(ctx, aw); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	if aw.Status.Phase == platformv1beta1.Phase(pipelinerunner.PhaseSucceeded) ||
		aw.Status.Phase == platformv1beta1.Phase(pipelinerunner.PhaseFailed) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: agentWorkflowRequeueInterval}, nil
}

func (r *AgentWorkflowReconciler) owner(aw *platformv1beta1.AgentWorkflow) pipelinerunner.OwnerRef {
	return pipelinerunner.OwnerRef{Kind: ownerKindAgentWorkflow, Namespace: aw.Namespace, Name: aw.Name, UID: string(aw.UID)}
}

// findOwnedWorkflow wraps Runner.FindByOwner with an extra check FindByOwner's own
// (kind, namespace, name)-only label match can't make: that the found Workflow actually
// belongs to THIS aw object, not a same-named PREDECESSOR that was deleted and recreated.
// Real, live-found bug (M19 e2e, Aug 2026): reconcileDelete never hard-deletes the Workflow
// it submitted (only patches spec.shutdown=Terminate, matching ModelArtifact/ModelBuild's
// own "Argo's own TTL/retention still GCs it" precedent) — so an AgentWorkflow deleted and
// reapplied with the identical name, before Argo's own TTL controller GCs the old run,
// would otherwise silently reattach to its predecessor's already-cancelled Workflow via
// FindByOwner's label match alone, since (kind, namespace, name) is identical across both
// generations even though the object itself is a fresh Create with a fresh UID. A stale
// match is treated exactly like "not found" — submit() then creates a genuinely new run;
// the orphaned stale Workflow is abandoned but harmless, the same fate FindByOwner's own
// doc already accepts for its "multiple matches, pick the newest" tie-break case.
func (r *AgentWorkflowReconciler) findOwnedWorkflow(ctx context.Context, aw *platformv1beta1.AgentWorkflow) (pipelinerunner.RunRef, bool, error) {
	ref, found, err := r.Runner.FindByOwner(ctx, r.owner(aw))
	if err != nil || !found {
		return ref, found, err
	}

	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(argo.WorkflowGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, wf); err != nil {
		return pipelinerunner.RunRef{}, false, fmt.Errorf("getting Workflow %s/%s to verify ownership: %w", ref.Namespace, ref.Name, err)
	}
	if wf.GetLabels()[platformv1beta1.LabelOwnerUID] != string(aw.UID) {
		return pipelinerunner.RunRef{}, false, nil
	}
	return ref, true, nil
}

// submit compiles aw (which requires aw to already carry a real UID — true here, since this
// is only reached after the finalizer-add Update above has persisted it at least once) and
// submits the result. A Compile/SubmitInline failure is terminal for this generation (surfaced
// on conditionAgentWorkflowSubmitted, PhaseFailed) rather than endlessly retried: both
// failure modes (a CompileOptions misconfiguration, or the API server rejecting the rendered
// Workflow) need an operator/spec fix, not a retry, to ever succeed.
func (r *AgentWorkflowReconciler) submit(ctx context.Context, aw *platformv1beta1.AgentWorkflow) (ctrl.Result, error) {
	wf, err := agentworkflow.Compile(aw, agentworkflow.CompileOptions{
		A2ACallerImage:   r.A2ACallerImage,
		GatewayName:      r.GatewayName,
		GatewayNamespace: r.GatewayNamespace,
		GatewayAudience:  r.GatewayAudience,
	})
	if err != nil {
		setCondition(&aw.Status.Conditions, aw.Generation, conditionAgentWorkflowSubmitted,
			metav1.ConditionFalse, "CompileFailed", err.Error())
		aw.Status.Phase = platformv1beta1.Phase(pipelinerunner.PhaseFailed)
		_ = r.Status().Update(ctx, aw)
		return ctrl.Result{}, err
	}

	ref, err := r.Runner.SubmitInline(ctx, wf, pipelinerunner.SubmitOptions{})
	if err != nil {
		setCondition(&aw.Status.Conditions, aw.Generation, conditionAgentWorkflowSubmitted,
			metav1.ConditionFalse, "SubmitFailed", err.Error())
		aw.Status.Phase = platformv1beta1.Phase(pipelinerunner.PhaseFailed)
		_ = r.Status().Update(ctx, aw)
		return ctrl.Result{}, err
	}

	setCondition(&aw.Status.Conditions, aw.Generation, conditionAgentWorkflowSubmitted, metav1.ConditionTrue, "Submitted", "")
	aw.Status.WorkflowRef = ref.Name
	aw.Status.Phase = platformv1beta1.Phase(pipelinerunner.PhasePending)
	if err := r.Status().Update(ctx, aw); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: agentWorkflowRequeueInterval}, nil
}

// syncStatus mirrors ref's current Argo state onto aw.status: overall phase, and every
// step's own phase/timestamps/output/session — driving approval gates (create on suspend,
// resume on Approved, cancel on Denied/Expired) along the way.
func (r *AgentWorkflowReconciler) syncStatus(ctx context.Context, aw *platformv1beta1.AgentWorkflow, ref pipelinerunner.RunRef) error {
	nodes, err := r.Runner.Nodes(ctx, ref)
	if err != nil {
		return err
	}

	prevSteps := make(map[string]platformv1beta1.AgentWorkflowStepStatus, len(aw.Status.Steps))
	for _, s := range aw.Status.Steps {
		prevSteps[s.Name] = s
	}

	newSteps := make([]platformv1beta1.AgentWorkflowStepStatus, 0, len(aw.Spec.Steps))
	var totalCost float64
	var haveCost bool
	for _, step := range aw.Spec.Steps {
		prev := prevSteps[step.Name]
		stepStatus, err := r.syncStep(ctx, aw, ref, step, prev, nodes)
		if err != nil {
			return fmt.Errorf("syncing step %q: %w", step.Name, err)
		}
		newSteps = append(newSteps, stepStatus)

		if stepStatus.SessionRef != "" && r.UsageStore != nil {
			usage, err := r.UsageStore.SumBySession(ctx, stepStatus.SessionRef)
			if err == nil {
				totalCost += usage.USDCost
				haveCost = true
			}
		}
	}
	aw.Status.Steps = newSteps
	if haveCost {
		aw.Status.CostUSD = resource.NewMilliQuantity(int64(totalCost*1000), resource.DecimalSI)
	}

	phase, message, err := r.Runner.Status(ctx, ref)
	if err != nil {
		return err
	}
	aw.Status.Phase = platformv1beta1.Phase(phase)
	switch phase {
	case pipelinerunner.PhaseFailed:
		setCondition(&aw.Status.Conditions, aw.Generation, conditionAgentWorkflowSubmitted, metav1.ConditionTrue, "WorkflowFailed", message)
	case pipelinerunner.PhaseSucceeded:
		setCondition(&aw.Status.Conditions, aw.Generation, conditionAgentWorkflowSubmitted, metav1.ConditionTrue, "WorkflowSucceeded", "")
	}
	return nil
}

// syncStep computes one step's own AgentWorkflowStepStatus from Argo's current node state,
// driving that step's approvalGate (if any) through create/resume/cancel along the way.
func (r *AgentWorkflowReconciler) syncStep(
	ctx context.Context,
	aw *platformv1beta1.AgentWorkflow,
	ref pipelinerunner.RunRef,
	step platformv1beta1.AgentWorkflowStep,
	prev platformv1beta1.AgentWorkflowStepStatus,
	nodes map[string]argo.NodeStatus,
) (platformv1beta1.AgentWorkflowStepStatus, error) {
	out := platformv1beta1.AgentWorkflowStepStatus{Name: step.Name, ApprovalRequestRef: prev.ApprovalRequestRef}
	runNode, runExists := nodes[step.Name]

	if step.ApprovalGate != nil {
		gateNode, gateExists := nodes[step.Name+approvalGateTaskSuffix]
		switch {
		case gateExists && gateNode.Phase == "Running":
			// Genuinely suspended right now — the exact moment the plan's own contract
			// says to create the ApprovalRequest.
			out.Phase = stepPhaseAwaitingApproval
			arName, err := r.ensureApprovalRequest(ctx, aw, step, prev.ApprovalRequestRef)
			if err != nil {
				return out, err
			}
			out.ApprovalRequestRef = arName

			decided, err := r.resolveApprovalDecision(ctx, aw.Namespace, arName)
			if err != nil {
				return out, err
			}
			switch decided {
			case platformv1beta1.ApprovalPhaseApproved:
				if err := r.Runner.Resume(ctx, ref, step.Name+approvalGateTaskSuffix); err != nil {
					return out, fmt.Errorf("resuming approval gate: %w", err)
				}
			case platformv1beta1.ApprovalPhaseDenied, platformv1beta1.ApprovalPhaseExpired:
				if err := r.Runner.Cancel(ctx, ref); err != nil {
					return out, fmt.Errorf("cancelling workflow after gate %s: %w", decided, err)
				}
				out.Phase = stepPhaseFailed
			}
			return out, nil
		case gateExists && (gateNode.Phase == "Failed" || gateNode.Phase == "Error"):
			out.Phase = stepPhaseFailed
			return out, nil
		case !gateExists || gateNode.Phase != "Succeeded":
			// Not yet reached (upstream dependencies still pending) or still Pending.
			out.Phase = stepPhasePending
			return out, nil
		}
		// gateNode.Phase == "Succeeded": the gate resolved (resumed on a prior reconcile,
		// or never actually suspended if pre-approved out of band) — fall through to the
		// step's own run-agent node exactly like a gate-less step.
	}

	out.Phase = translateNodePhase(runNode, runExists)
	if runExists {
		out.SessionRef = platformv1beta1.AgentSessionName(step.AgentRef, agentworkflow.TaskID(aw, step.Name))
		out.StartedAt = toMetaTime(runNode.StartedAt)
		out.FinishedAt = toMetaTime(runNode.FinishedAt)
		if o := runNode.Outputs[agentworkflowOutputParamName]; o != "" {
			out.OutputSummary = truncateOutputSummary(o)
		}
	}
	return out, nil
}

// agentworkflowOutputParamName mirrors pkg/agentworkflow's own unexported outputParamName —
// the run-agent template's one declared output parameter.
const agentworkflowOutputParamName = "output"

// outputSummaryMaxLen mirrors AgentWorkflowStepStatus.OutputSummary's own CRD MaxLength.
const outputSummaryMaxLen = 1024

func truncateOutputSummary(s string) string {
	if len(s) <= outputSummaryMaxLen {
		return s
	}
	return s[:outputSummaryMaxLen]
}

// translateNodePhase maps one Argo run-agent node's raw phase into the AgentWorkflowStepStatus
// vocabulary. A node that doesn't exist yet (Argo hasn't scheduled it — its dependencies
// haven't completed) or carries an empty phase reads as Pending, matching
// pkg/pipelinerunner/argo.Runner.Status's own "no phase yet = Pending" convention.
func translateNodePhase(node argo.NodeStatus, exists bool) string {
	if !exists || node.Phase == "" {
		return stepPhasePending
	}
	switch node.Phase {
	case "Pending":
		return stepPhasePending
	case "Running":
		return stepPhaseRunning
	case "Succeeded":
		return stepPhaseSucceeded
	case "Failed", "Error":
		return stepPhaseFailed
	case "Skipped", "Omitted":
		return stepPhaseSkipped
	default:
		return stepPhaseFailed
	}
}

func toMetaTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	mt := metav1.NewTime(*t)
	return &mt
}

// ensureApprovalRequest returns existingRef unchanged if already set (idempotent — this
// controller creates a WorkflowStep's ApprovalRequest exactly once), otherwise resolves
// step.ApprovalGate.PolicyRef's own ttlSeconds and creates a new one, owned by aw so
// .Owns(&ApprovalRequest{}) (see SetupWithManager) wakes this reconciler the instant a
// decision lands rather than waiting for the next poll.
func (r *AgentWorkflowReconciler) ensureApprovalRequest(
	ctx context.Context, aw *platformv1beta1.AgentWorkflow, step platformv1beta1.AgentWorkflowStep, existingRef string,
) (string, error) {
	if existingRef != "" {
		return existingRef, nil
	}

	ttl := time.Duration(agentWorkflowApprovalDefaultTTLSeconds) * time.Second
	policy := &platformv1beta1.ApprovalPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: aw.Namespace, Name: step.ApprovalGate.PolicyRef}, policy); err == nil {
		if policy.Spec.TTLSeconds != nil {
			ttl = time.Duration(*policy.Spec.TTLSeconds) * time.Second
		}
	}

	ar := &platformv1beta1.ApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aw.Name + "-" + step.Name + approvalGateTaskSuffix,
			Namespace: aw.Namespace,
		},
		Spec: platformv1beta1.ApprovalRequestSpec{
			PolicyRef: step.ApprovalGate.PolicyRef,
			AgentRef:  step.AgentRef,
			Subject: platformv1beta1.ApprovalSubject{
				Kind:        "WorkflowStep",
				WorkflowRef: aw.Name,
				Step:        step.Name,
				Summary:     fmt.Sprintf("AgentWorkflow %s step %s awaiting approval", aw.Name, step.Name),
			},
			ExpiresAt: metav1.NewTime(time.Now().Add(ttl)),
		},
	}
	if err := controllerutil.SetControllerReference(aw, ar, r.Scheme); err != nil {
		return "", fmt.Errorf("setting owner reference: %w", err)
	}
	if err := r.Create(ctx, ar); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return ar.Name, nil
		}
		return "", fmt.Errorf("creating ApprovalRequest: %w", err)
	}
	return ar.Name, nil
}

// resolveApprovalDecision returns arName's own status.phase, or ApprovalPhasePending if it
// can't be read (not found yet — a Create just above may not have hit this reconciler's own
// cache; treated as "no decision yet," never as an error, since the next poll/watch-trigger
// resolves it).
func (r *AgentWorkflowReconciler) resolveApprovalDecision(ctx context.Context, namespace, arName string) (string, error) {
	ar := &platformv1beta1.ApprovalRequest{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: arName}, ar); err != nil {
		if apierrors.IsNotFound(err) {
			return platformv1beta1.ApprovalPhasePending, nil
		}
		return "", fmt.Errorf("getting ApprovalRequest %s/%s: %w", namespace, arName, err)
	}
	if ar.Status.Phase == "" {
		return platformv1beta1.ApprovalPhasePending, nil
	}
	return ar.Status.Phase, nil
}

func (r *AgentWorkflowReconciler) reconcileDelete(ctx context.Context, aw *platformv1beta1.AgentWorkflow) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(aw, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.Runner != nil {
		if ref, found, err := r.Runner.FindByOwner(ctx, r.owner(aw)); err == nil && found {
			// Best-effort, matching ModelArtifactReconciler.reconcileDelete's identical
			// precedent: Argo's own TTL/retention still GCs an orphaned Workflow even if
			// this cancel is lost to a crash between here and the finalizer removal.
			_ = r.Runner.Cancel(ctx, ref)
		}
	}

	controllerutil.RemoveFinalizer(aw, platformv1beta1.Finalizer)
	if err := r.Update(ctx, aw); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentWorkflowReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.AgentWorkflow{}).
		Owns(&platformv1beta1.ApprovalRequest{}).
		Named("agentworkflow").
		Complete(r)
}
