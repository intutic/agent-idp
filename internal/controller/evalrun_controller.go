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
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/argoevents"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

const (
	conditionEvalRunStarted = "Started"
	// evalRunnerLabel admits the runner to the chart's development MinIO (docs/guides/harbor.md).
	evalRunnerLabel     = "platform.agentidp.io/eval-runner"
	evalRunLabel        = "platform.agentidp.io/eval-run"
	evalRunnerContainer = "harbor"
	evalRunWait         = 30 * time.Second
	defaultEvalHistory  = 10
)

// EvalRunReconciler runs a PipelineBinding's evaluation (spec.eval) once per EvalRun: it
// renders the Harbor runner Job (images/harbor-runner) in the run's namespace, follows it, and
// copies the runner's summary (its termination message) into status. A finished run keeps its
// Job, so `kubectl logs job/<run>` works, until the binding's historyLimit prunes the run.
type EvalRunReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// RunnerImage is the default runner image (HARBOR_RUNNER_IMAGE); spec.eval.image overrides it.
	RunnerImage string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=evalruns,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=evalruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=evalruns/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete

// Reconcile is the EvalRun loop.
func (r *EvalRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	run := &platformv1beta1.EvalRun{}
	if err := r.Get(ctx, req.NamespacedName, run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if run.Status.Phase == platformv1beta1.EvalRunSucceeded || run.Status.Phase == platformv1beta1.EvalRunFailed || !run.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if run.Status.Job == "" {
		return r.start(ctx, run)
	}
	return r.follow(ctx, run)
}

// start renders the Job once the binding, its service, its agent and its results Secret are in
// place; until then the run stays Pending and says what it waits for.
func (r *EvalRunReconciler) start(ctx context.Context, run *platformv1beta1.EvalRun) (ctrl.Result, error) {
	pb := &platformv1beta1.PipelineBinding{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: run.Spec.PipelineBindingRef}, pb); err != nil {
		if apierrors.IsNotFound(err) {
			return r.wait(ctx, run, "BindingNotFound", "PipelineBinding "+run.Spec.PipelineBindingRef+" not found")
		}
		return ctrl.Result{}, err
	}
	ev := pb.Spec.Eval
	if ev == nil {
		return r.wait(ctx, run, "EvalNotConfigured", "PipelineBinding "+pb.Name+" has no spec.eval")
	}
	// The binding owns its runs (deleting it deletes them) and labels them for its history.
	if !metav1.IsControlledBy(run, pb) || run.Labels[argoevents.LabelBinding] != pb.Namespace+"."+pb.Name {
		if err := controllerutil.SetControllerReference(pb, run, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if run.Labels == nil {
			run.Labels = map[string]string{}
		}
		run.Labels[argoevents.LabelBinding] = pb.Namespace + "." + pb.Name
		if err := r.Update(ctx, run); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if reason, msg, err := r.checkInputs(ctx, run, ev); err != nil || reason != "" {
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.wait(ctx, run, reason, msg)
	}
	image := ev.Image
	if image == "" {
		image = r.RunnerImage
	}
	if image == "" {
		return r.wait(ctx, run, "NoRunnerImage", "the operator has no HARBOR_RUNNER_IMAGE and spec.eval.image is empty")
	}
	if ev.Agent != nil {
		agent := &platformv1beta1.ManagedAgent{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: ev.Agent.Name}, agent); err != nil {
			if apierrors.IsNotFound(err) {
				return r.wait(ctx, run, "AgentNotFound", "ManagedAgent "+ev.Agent.Name+" not found")
			}
			return ctrl.Result{}, err
		}
		run.Status.AgentGeneration = agent.Generation
	}
	job := buildEvalJob(run, ev, image)
	if err := controllerutil.SetControllerReference(run, job, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("creating runner Job %s: %w", job.Name, err)
	}
	logf.FromContext(ctx).Info("Created Job for EvalRun", "job", job.Name, "binding", pb.Name)
	now := metav1.Now()
	run.Status.Job, run.Status.StartTime, run.Status.Phase = job.Name, &now, platformv1beta1.EvalRunRunning
	setCondition(&run.Status.Conditions, run.Generation, conditionEvalRunStarted, metav1.ConditionTrue, "JobCreated", "Job "+job.Name)
	return ctrl.Result{}, client.IgnoreNotFound(r.Status().Update(ctx, run))
}

// checkInputs answers why the Job cannot run yet: the service is missing, is not Native, or does
// not admit the runner's ServiceAccount, or the results Secret is missing. Each would otherwise
// fail inside the runner, after the Job started, or leave its pod unable to start.
func (r *EvalRunReconciler) checkInputs(ctx context.Context, run *platformv1beta1.EvalRun, ev *platformv1beta1.PipelineBindingEval) (string, string, error) {
	svc := &platformv1beta1.SandboxService{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: ev.SandboxServiceRef}, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return "SandboxServiceNotFound", "SandboxService " + ev.SandboxServiceRef + " not found", nil
		}
		return "", "", err
	}
	if svc.Spec.Flavor != platformv1beta1.SandboxServiceFlavorNative {
		return "SandboxServiceNotNative", "SandboxService " + svc.Name + " is " + string(svc.Spec.Flavor) + "; the runner needs a Native one", nil
	}
	admitted := svc.Spec.Auth != nil && slices.ContainsFunc(svc.Spec.Auth.ServiceAccounts, func(sa platformv1beta1.SandboxServiceAccount) bool {
		return sa.Namespace == run.Namespace && sa.Name == ev.ServiceAccountName
	})
	if !admitted {
		return "ServiceAccountNotAdmitted", fmt.Sprintf("SandboxService %s's auth.serviceAccounts does not list %s/%s", svc.Name, run.Namespace, ev.ServiceAccountName), nil
	}
	if ev.Results != nil {
		if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: ev.Results.CredentialsSecretRef}, &corev1.Secret{}); err != nil {
			if apierrors.IsNotFound(err) {
				return "ResultsSecretNotFound", "Secret " + ev.Results.CredentialsSecretRef + " not found", nil
			}
			return "", "", err
		}
	}
	return "", "", nil
}

func (r *EvalRunReconciler) wait(ctx context.Context, run *platformv1beta1.EvalRun, reason, msg string) (ctrl.Result, error) {
	run.Status.Phase = platformv1beta1.EvalRunPending
	setCondition(&run.Status.Conditions, run.Generation, conditionEvalRunStarted, metav1.ConditionFalse, reason, msg)
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: evalRunWait}, nil
}

// follow copies the Job's outcome and the runner's summary into status once the Job finishes,
// then prunes the binding's history.
func (r *EvalRunReconciler) follow(ctx context.Context, run *platformv1beta1.EvalRun) (ctrl.Result, error) {
	job := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: run.Status.Job}, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.finish(ctx, run, platformv1beta1.EvalRunFailed, &platformv1beta1.EvalRunSummary{Message: "the runner Job was deleted before it finished"})
	}
	phase := ""
	for _, c := range job.Status.Conditions {
		switch {
		case c.Status != corev1.ConditionTrue:
		case c.Type == batchv1.JobComplete:
			phase = platformv1beta1.EvalRunSucceeded
		case c.Type == batchv1.JobFailed:
			phase = platformv1beta1.EvalRunFailed
		}
	}
	if phase == "" {
		return ctrl.Result{}, nil // the Job's own update requeues the run
	}
	summary, err := r.summary(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.finish(ctx, run, phase, summary)
}

// summary reads the runner's one-line JSON summary from its pod's termination message.
func (r *EvalRunReconciler) summary(ctx context.Context, job *batchv1.Job) (*platformv1beta1.EvalRunSummary, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return nil, fmt.Errorf("listing the runner's pods: %w", err)
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == evalRunnerContainer && cs.State.Terminated != nil && cs.State.Terminated.Message != "" {
				return parseEvalSummary(cs.State.Terminated.Message), nil
			}
		}
	}
	return &platformv1beta1.EvalRunSummary{Message: "the runner left no summary (see the Job's logs)"}, nil
}

func (r *EvalRunReconciler) finish(ctx context.Context, run *platformv1beta1.EvalRun, phase string, summary *platformv1beta1.EvalRunSummary) error {
	now := metav1.Now()
	run.Status.Phase, run.Status.CompletionTime, run.Status.Summary = phase, &now, summary
	if err := r.Status().Update(ctx, run); err != nil {
		return client.IgnoreNotFound(err)
	}
	logf.FromContext(ctx).Info("Finished EvalRun", "phase", phase, "meanReward", summary.MeanReward)
	return r.prune(ctx, run)
}

// prune deletes the binding's oldest finished runs beyond its historyLimit.
func (r *EvalRunReconciler) prune(ctx context.Context, run *platformv1beta1.EvalRun) error {
	limit := defaultEvalHistory
	pb := &platformv1beta1.PipelineBinding{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: run.Spec.PipelineBindingRef}, pb); err == nil && pb.Spec.Eval != nil && pb.Spec.Eval.HistoryLimit > 0 {
		limit = int(pb.Spec.Eval.HistoryLimit)
	}
	var list platformv1beta1.EvalRunList
	if err := r.List(ctx, &list, client.InNamespace(run.Namespace), client.MatchingLabels{argoevents.LabelBinding: run.Labels[argoevents.LabelBinding]}); err != nil {
		return fmt.Errorf("listing EvalRuns: %w", err)
	}
	var done []platformv1beta1.EvalRun
	for _, it := range list.Items {
		if it.Status.Phase == platformv1beta1.EvalRunSucceeded || it.Status.Phase == platformv1beta1.EvalRunFailed {
			done = append(done, it)
		}
	}
	slices.SortFunc(done, func(a, b platformv1beta1.EvalRun) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	for i := limit; i < len(done); i++ {
		if err := r.Delete(ctx, &done[i], client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting EvalRun %s: %w", done[i].Name, err)
		}
	}
	return nil
}

// buildEvalJob renders the runner Job for run from the binding's eval: the runner's arguments,
// the sandbox service's URL and a projected token for it, the evaluated agent, the results
// store, then the eval's own env (last, so it may override).
func buildEvalJob(run *platformv1beta1.EvalRun, ev *platformv1beta1.PipelineBindingEval, image string) *batchv1.Job {
	args := slices.Clone(ev.Args)
	if !slices.ContainsFunc(args, func(a string) bool { return a == "--job-name" || len(a) > 11 && a[:11] == "--job-name=" }) {
		args = append(args, "--job-name", run.Name)
	}
	env := []corev1.EnvVar{
		{Name: "AGENTIDP_SANDBOX_URL", Value: fmt.Sprintf("http://%s.%s.svc.cluster.local", sandboxserver.ServerName(ev.SandboxServiceRef), run.Namespace)},
		{Name: "AGENTIDP_SANDBOX_TOKEN_FILE", Value: "/var/run/agentidp/token"},
		{Name: "AGENTIDP_NAMESPACE", Value: run.Namespace},
	}
	if a := ev.Agent; a != nil {
		name := "AGENTIDP_REPLAY_AGENT"
		if a.Method == "Bridge" {
			name = "AGENTIDP_BRIDGE_AGENT"
		}
		env = append(env, corev1.EnvVar{Name: name, Value: a.Name})
	}
	if res := ev.Results; res != nil {
		key := func(k string) *corev1.EnvVarSource {
			return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: res.CredentialsSecretRef}, Key: k}}
		}
		env = append(env, corev1.EnvVar{Name: "AGENTIDP_RESULTS_URL", Value: res.URL},
			corev1.EnvVar{Name: "AWS_ACCESS_KEY_ID", ValueFrom: key("accessKeyId")},
			corev1.EnvVar{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: key("secretAccessKey")})
		if res.Endpoint != "" {
			env = append(env, corev1.EnvVar{Name: "AWS_ENDPOINT_URL", Value: res.Endpoint})
		}
	}
	env = append(env, ev.Env...)
	labels := map[string]string{evalRunnerLabel: "true", evalRunLabel: run.Name}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: run.Name, Namespace: run.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To[int32](0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName:           ev.ServiceAccountName,
					AutomountServiceAccountToken: ptr.To(false),
					RestartPolicy:                corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name: evalRunnerContainer, Image: image, Args: args, Env: env,
						VolumeMounts: []corev1.VolumeMount{{Name: "token", MountPath: "/var/run/agentidp", ReadOnly: true}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
					Volumes: []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
						Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
							Audience: sandboxserver.Audience, ExpirationSeconds: ptr.To[int64](3600), Path: "token",
						}}},
					}}}},
				},
			},
		},
	}
}

// parseEvalSummary maps the runner's summary line (images/harbor-runner/run.py) onto status;
// a line that is not its JSON becomes the message.
func parseEvalSummary(line string) *platformv1beta1.EvalRunSummary {
	var raw struct {
		Trials      int32    `json:"trials"`
		Rewarded    int32    `json:"rewarded"`
		Errors      int32    `json:"errors"`
		MeanReward  *float64 `json:"meanReward"`
		RewardSEM   *float64 `json:"rewardSEM"`
		Results     []string `json:"results"`
		UploadError string   `json:"uploadError"`
		Exceptions  []string `json:"exceptions"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return &platformv1beta1.EvalRunSummary{Message: "unreadable runner summary: " + line[:min(len(line), 300)]}
	}
	s := &platformv1beta1.EvalRunSummary{Trials: raw.Trials, Rewarded: raw.Rewarded, Errors: raw.Errors, Results: raw.Results}
	if raw.MeanReward != nil {
		s.MeanReward = strconv.FormatFloat(*raw.MeanReward, 'f', -1, 64)
	}
	if raw.RewardSEM != nil {
		s.RewardSEM = strconv.FormatFloat(*raw.RewardSEM, 'f', -1, 64)
	}
	switch {
	case raw.UploadError != "":
		s.Message = "results not uploaded: " + raw.UploadError
	case len(raw.Exceptions) > 0:
		s.Message = raw.Exceptions[0]
	}
	return s
}

// SetupWithManager registers the controller; the runner Job's updates requeue its run.
func (r *EvalRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.EvalRun{}).
		Owns(&batchv1.Job{}).
		Named("evalrun").
		Complete(r)
}
