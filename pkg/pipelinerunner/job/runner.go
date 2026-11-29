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

// Package job runs a build as one batch/v1 Job that Kueue admits (a kueue-job PipelineClass,
// M23j); an openrl build's server, loop and export run in that Job's one pod. The Job is made
// suspended with its tenant's queue label: Kueue starts it once admitted, on this cluster or, when
// the queue carries a MultiKueue admission check, on the fleet cluster that admits it, whose Job
// status Kueue copies back here. Jobs are read and written as unstructured, so the operator keeps
// no cache of every Job in the cluster.
package job

import (
	"context"
	"fmt"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// QueueLabel is Kueue's queue label on a Job.
const QueueLabel = "kueue.x-k8s.io/queue-name"

var (
	jobGVK     = batchv1.SchemeGroupVersion.WithKind("Job")
	jobListGVK = batchv1.SchemeGroupVersion.WithKind("JobList")
)

// Runner runs builds as Jobs for one kueue-job class.
type Runner struct {
	Client client.Client
	Class  *platformv1beta1.PipelineClassKueueJob
}

var _ pipelinerunner.Runner = (*Runner)(nil)

func (r *Runner) namespace() string {
	if r.Class.Namespace != "" {
		return r.Class.Namespace
	}
	return "agentidp-pipelines"
}

func ownerLabels(owner pipelinerunner.OwnerRef) map[string]string {
	l := map[string]string{
		platformv1beta1.LabelOwnerKind:      owner.Kind,
		platformv1beta1.LabelOwnerNamespace: owner.Namespace,
		platformv1beta1.LabelOwnerName:      owner.Name,
	}
	if owner.UID != "" {
		l[platformv1beta1.LabelOwnerUID] = owner.UID
	}
	return l
}

// ParamEnv is the environment variable a build parameter reaches the container as:
// export-prefix as PARAM_EXPORT_PREFIX.
func ParamEnv(name string) string {
	return "PARAM_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

// Submit makes the build's Job, suspended, in the class's namespace.
func (r *Runner) Submit(ctx context.Context, templateRef string, params map[string]string, owner pipelinerunner.OwnerRef,
	opts pipelinerunner.SubmitOptions) (pipelinerunner.RunRef, error) {
	i := slices.IndexFunc(r.Class.Pipelines, func(p platformv1beta1.KueueJobPipeline) bool { return p.Name == templateRef })
	if i < 0 {
		return pipelinerunner.RunRef{}, fmt.Errorf("the class runs no pipeline %q", templateRef)
	}
	p := r.Class.Pipelines[i]
	env := slices.Clone(p.Env)
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		env = append(env, corev1.EnvVar{Name: ParamEnv(k), Value: params[k]})
	}
	labels := ownerLabels(owner)
	labels[platformv1beta1.LabelManaged] = "true"
	if opts.QueueName != "" {
		labels[QueueLabel] = opts.QueueName
	}
	pod := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers: []corev1.Container{{Name: "build", Image: p.Image, Command: p.Command, Args: p.Args,
			Env: env, Resources: p.Resources}},
	}
	if p.RLServer != nil {
		if params["rl-image"] == "" || params["rl-command"] == "" {
			return pipelinerunner.RunRef{}, fmt.Errorf("pipeline %q is an openrl pipeline and the build gave no RL loop", templateRef)
		}
		withRL(&pod, p.RLServer, params)
	}
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "aidp-build-", Namespace: r.namespace(), Labels: labels},
		Spec: batchv1.JobSpec{
			// Kueue starts the Job once admitted; a failed build is final, as on the other engines.
			Suspend:      ptr.To(true),
			BackoffLimit: ptr.To[int32](0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: ownerLabels(owner)},
				Spec:       pod,
			},
		},
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(j)
	if err != nil {
		return pipelinerunner.RunRef{}, err
	}
	u := &unstructured.Unstructured{Object: obj}
	u.SetGroupVersionKind(jobGVK)
	if err := r.Client.Create(ctx, u); err != nil {
		return pipelinerunner.RunRef{}, fmt.Errorf("creating the build's Job: %w", err)
	}
	return pipelinerunner.RunRef{Name: u.GetName(), Namespace: u.GetNamespace()}, nil
}

// withRL makes pod an openrl build's (the Argo template aidp-rl-openrl in one pod): the OpenRL
// server first, a native sidecar bound to 127.0.0.1 that nothing outside the pod reaches (it has
// no auth and saves to any path given); then the tenant's loop, an init container, so it runs to
// completion before the build container publishes the adapter it saved. The loop is the tenant's
// code: the pod gets no service-account token, and the loop sees the server's data read-only and
// none of the build's parameters or Secrets.
func withRL(pod *corev1.PodSpec, rl *platformv1beta1.KueueJobRLServer, params map[string]string) {
	dataSize := resource.MustParse("20Gi")
	if rl.DataSize != nil {
		dataSize = *rl.DataSize
	}
	pod.AutomountServiceAccountToken = ptr.To(false)
	pod.Volumes = append(pod.Volumes,
		corev1.Volume{Name: "openrl-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &dataSize}}},
		corev1.Volume{Name: "openrl-tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	pod.InitContainers = append(pod.InitContainers,
		corev1.Container{
			Name: "openrl-server", Image: rl.Image, RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
			Env: []corev1.EnvVar{
				{Name: "BASE_MODEL", Value: params["base-model"]},
				{Name: "OPEN_RL_TMP_DIR", Value: "/data"},
				{Name: "HF_HOME", Value: "/data/hf"},
				{Name: "ENABLE_GCP_TRACE", Value: "0"},
			},
			// kubelet probes dial the pod IP; the server listens on loopback, so the probe runs inside.
			StartupProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"python", "-c",
					"import urllib.request; urllib.request.urlopen('http://127.0.0.1:8000/api/v1/healthz', timeout=5)"}}},
				PeriodSeconds: 5, FailureThreshold: 120,
			},
			Resources: rl.Resources,
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			VolumeMounts: []corev1.VolumeMount{{Name: "openrl-data", MountPath: "/data"}, {Name: "openrl-tmp", MountPath: "/tmp"}},
		},
		corev1.Container{
			Name: "loop", Image: params["rl-image"], Command: []string{"sh", "-c"}, Args: []string{params["rl-command"]},
			Env: []corev1.EnvVar{
				{Name: "TINKER_BASE_URL", Value: "http://127.0.0.1:8000"},
				{Name: "OPENRL_BASE_URL", Value: "http://127.0.0.1:8000"},
				// OpenRL checks no key; Tinker clients require one to be set.
				{Name: "TINKER_API_KEY", Value: "tml-unused"},
			},
			Resources:    rl.LoopResources,
			VolumeMounts: []corev1.VolumeMount{{Name: "openrl-data", MountPath: "/openrl-data", ReadOnly: true}},
		})
	pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts,
		corev1.VolumeMount{Name: "openrl-data", MountPath: "/data", ReadOnly: true})
}

// FindByOwner returns owner's newest Job.
func (r *Runner) FindByOwner(ctx context.Context, owner pipelinerunner.OwnerRef) (pipelinerunner.RunRef, bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(jobListGVK)
	if err := r.Client.List(ctx, list, client.InNamespace(r.namespace()), client.MatchingLabels(ownerLabels(owner))); err != nil {
		return pipelinerunner.RunRef{}, false, fmt.Errorf("listing Jobs for owner %+v: %w", owner, err)
	}
	if len(list.Items) == 0 {
		return pipelinerunner.RunRef{}, false, nil
	}
	newest := slices.MaxFunc(list.Items, func(a, b unstructured.Unstructured) int {
		return a.GetCreationTimestamp().Compare(b.GetCreationTimestamp().Time)
	})
	return pipelinerunner.RunRef{Name: newest.GetName(), Namespace: newest.GetNamespace()}, true, nil
}

func (r *Runner) get(ctx context.Context, ref pipelinerunner.RunRef) (*batchv1.Job, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(jobGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, u); err != nil {
		return nil, err
	}
	j := &batchv1.Job{}
	return j, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, j)
}

// Status maps the Job: Complete is Succeeded, Failed is Failed, suspended (not yet admitted) is
// Pending, anything else Running.
func (r *Runner) Status(ctx context.Context, ref pipelinerunner.RunRef) (pipelinerunner.Phase, string, error) {
	j, err := r.get(ctx, ref)
	if err != nil {
		return "", "", fmt.Errorf("getting Job %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return pipelinerunner.PhaseSucceeded, c.Message, nil
		case batchv1.JobFailed:
			return pipelinerunner.PhaseFailed, c.Message, nil
		}
	}
	if ptr.Deref(j.Spec.Suspend, false) {
		return pipelinerunner.PhasePending, "waiting for Kueue to admit the Job", nil
	}
	return pipelinerunner.PhaseRunning, "", nil
}

// Outputs is empty: a build's exports come from the model store by export-prefix.
func (r *Runner) Outputs(context.Context, pipelinerunner.RunRef) (map[string]string, error) {
	return map[string]string{}, nil
}

// Cancel deletes the Job and its pods; under MultiKueue, Kueue then deletes the copy that runs on
// a worker.
func (r *Runner) Cancel(ctx context.Context, ref pipelinerunner.RunRef) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(jobGVK)
	u.SetNamespace(ref.Namespace)
	u.SetName(ref.Name)
	err := r.Client.Delete(ctx, u, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
