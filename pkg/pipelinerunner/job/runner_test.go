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

package job

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

func newRunner(t *testing.T) (*Runner, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&batchv1.Job{}).Build()
	return &Runner{Client: c, Class: &platformv1beta1.PipelineClassKueueJob{
		Namespace: "agentidp-pipelines",
		Pipelines: []platformv1beta1.KueueJobPipeline{{
			Name: "stub", Image: "rclone/rclone:1.75.2", Command: []string{"/bin/sh", "-c", "echo $PARAM_METHOD"},
			Env: []corev1.EnvVar{{Name: "STORE", Value: "s3"}},
		}},
	}}, c
}

var owner = pipelinerunner.OwnerRef{Kind: "ModelBuild", Namespace: "team", Name: "b", UID: "u1"}

// A build is one suspended Job in its queue: Kueue starts it once admitted (and, through
// MultiKueue, on the cluster that admits it). Its parameters are the container's PARAM_ variables.
func TestSubmitMakesASuspendedJobInTheQueue(t *testing.T) {
	r, c := newRunner(t)
	ctx := context.Background()
	ref, err := r.Submit(ctx, "stub", map[string]string{"method": "lora", "export-prefix": "team/b"}, owner,
		pipelinerunner.SubmitOptions{QueueName: "tenant-acme-mk"})
	if err != nil {
		t.Fatal(err)
	}
	var j batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: "agentidp-pipelines", Name: ref.Name}, &j); err != nil {
		t.Fatal(err)
	}
	if j.Spec.Suspend == nil || !*j.Spec.Suspend {
		t.Error("the Job is made suspended: Kueue starts it")
	}
	if j.Labels[QueueLabel] != "tenant-acme-mk" || j.Labels[platformv1beta1.LabelOwnerUID] != "u1" {
		t.Errorf("labels %v", j.Labels)
	}
	if j.Spec.TTLSecondsAfterFinished != nil {
		t.Error("no TTL: the build reads the Job's outcome")
	}
	ctr := j.Spec.Template.Spec.Containers[0]
	if ctr.Image != "rclone/rclone:1.75.2" || j.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("container %s, restart %s", ctr.Image, j.Spec.Template.Spec.RestartPolicy)
	}
	for _, want := range []corev1.EnvVar{{Name: "STORE", Value: "s3"}, {Name: "PARAM_METHOD", Value: "lora"}, {Name: "PARAM_EXPORT_PREFIX", Value: "team/b"}} {
		if !slices.Contains(ctr.Env, want) {
			t.Errorf("env %v lacks %v", ctr.Env, want)
		}
	}

	if _, err := r.Submit(ctx, "openrl", nil, owner, pipelinerunner.SubmitOptions{}); err == nil {
		t.Error("a pipeline the class does not run is refused")
	}
}

// An openrl pipeline runs the build in one pod: the OpenRL server as a native sidecar, the loop
// as an init container that finishes before the export container, no service-account token, and
// the loop sees the server's data read-only and none of the build's parameters.
func TestSubmitOpenRLRunsServerLoopAndExportInOnePod(t *testing.T) {
	r, c := newRunner(t)
	r.Class.Pipelines = append(r.Class.Pipelines, platformv1beta1.KueueJobPipeline{
		Name: "aidp-rl-openrl", Image: "model-onboard:dev", Command: []string{"python3", "/app/export_adapter.py"},
		RLServer: &platformv1beta1.KueueJobRLServer{Image: "openrl-server:dev"},
	})
	ctx := context.Background()
	if _, err := r.Submit(ctx, "aidp-rl-openrl", map[string]string{"s3-prefix": "builds/team/b"}, owner, pipelinerunner.SubmitOptions{}); err == nil {
		t.Error("an openrl pipeline without the build's loop is refused")
	}
	ref, err := r.Submit(ctx, "aidp-rl-openrl", map[string]string{
		"base-model": "Qwen/Qwen2.5-0.5B", "rl-image": "loop:dev", "rl-command": "'python' 'tiny_rl.py'", "s3-prefix": "builds/team/b",
	}, owner, pipelinerunner.SubmitOptions{QueueName: "tenant-acme"})
	if err != nil {
		t.Fatal(err)
	}
	var j batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: "agentidp-pipelines", Name: ref.Name}, &j); err != nil {
		t.Fatal(err)
	}
	pod := j.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the loop is the tenant's code: no service-account token")
	}
	if len(pod.InitContainers) != 2 {
		t.Fatalf("init containers %d, want the server then the loop", len(pod.InitContainers))
	}
	server, loop, export := pod.InitContainers[0], pod.InitContainers[1], pod.Containers[0]
	if server.Image != "openrl-server:dev" || server.RestartPolicy == nil || *server.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
		!slices.Contains(server.Env, corev1.EnvVar{Name: "BASE_MODEL", Value: "Qwen/Qwen2.5-0.5B"}) {
		t.Errorf("server %+v: a native sidecar on the build's base", server)
	}
	if loop.Image != "loop:dev" || loop.RestartPolicy != nil || !slices.Equal(loop.Args, []string{"'python' 'tiny_rl.py'"}) {
		t.Errorf("loop %+v: an init container running the build's command", loop)
	}
	for _, e := range loop.Env {
		if strings.HasPrefix(e.Name, "PARAM_") || e.Name == "STORE" {
			t.Errorf("the loop sees %s", e.Name)
		}
	}
	if len(loop.VolumeMounts) != 1 || !loop.VolumeMounts[0].ReadOnly || len(export.VolumeMounts) != 1 || !export.VolumeMounts[0].ReadOnly ||
		export.VolumeMounts[0].MountPath != "/data" {
		t.Errorf("mounts: loop %v, export %v", loop.VolumeMounts, export.VolumeMounts)
	}
	if !slices.Contains(export.Env, corev1.EnvVar{Name: "PARAM_S3_PREFIX", Value: "builds/team/b"}) {
		t.Errorf("export env %v", export.Env)
	}
	if v := pod.Volumes[0]; v.EmptyDir == nil || v.EmptyDir.SizeLimit == nil || v.EmptyDir.SizeLimit.String() != "20Gi" {
		t.Errorf("data volume %+v", v)
	}
}

func TestFindStatusAndCancel(t *testing.T) {
	r, c := newRunner(t)
	ctx := context.Background()
	if _, found, err := r.FindByOwner(ctx, owner); err != nil || found {
		t.Fatalf("found %v, err %v before any submit", found, err)
	}
	old, err := r.Submit(ctx, "stub", nil, owner, pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The fake client gives no creation times: the newest Job must still win.
	var oldJob batchv1.Job
	_ = c.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: old.Name}, &oldJob)
	oldJob.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	_ = c.Update(ctx, &oldJob)
	ref, err := r.Submit(ctx, "stub", nil, owner, pipelinerunner.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var newJob batchv1.Job
	_ = c.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &newJob)
	newJob.CreationTimestamp = metav1.NewTime(time.Now())
	_ = c.Update(ctx, &newJob)
	got, found, err := r.FindByOwner(ctx, owner)
	if err != nil || !found || got != ref {
		t.Fatalf("FindByOwner = %v %v %v, want %v", got, found, err, ref)
	}
	if _, found, _ := r.FindByOwner(ctx, pipelinerunner.OwnerRef{Kind: "ModelBuild", Namespace: "team", Name: "b", UID: "other"}); found {
		t.Error("another object of the same name does not adopt the run")
	}

	phase := func() pipelinerunner.Phase {
		t.Helper()
		p, _, err := r.Status(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := phase(); p != pipelinerunner.PhasePending {
		t.Errorf("suspended: %s", p)
	}
	set := func(mut func(*batchv1.Job)) {
		var j batchv1.Job
		_ = c.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &j)
		mut(&j)
		status := j.Status
		if err := c.Update(ctx, &j); err != nil {
			t.Fatal(err)
		}
		j.Status = status
		if err := c.Status().Update(ctx, &j); err != nil {
			t.Fatal(err)
		}
	}
	set(func(j *batchv1.Job) { j.Spec.Suspend = new(false) })
	if p := phase(); p != pipelinerunner.PhaseRunning {
		t.Errorf("admitted: %s", p)
	}
	set(func(j *batchv1.Job) {
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}}
	})
	if p, msg, _ := r.Status(ctx, ref); p != pipelinerunner.PhaseFailed || msg != "BackoffLimitExceeded" {
		t.Errorf("failed: %s %q", p, msg)
	}
	set(func(j *batchv1.Job) {
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	})
	if p := phase(); p != pipelinerunner.PhaseSucceeded {
		t.Errorf("complete: %s", p)
	}
	if out, err := r.Outputs(ctx, ref); err != nil || len(out) != 0 {
		t.Errorf("outputs %v %v", out, err)
	}

	if err := r.Cancel(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("cancelled Job still there: %v", err)
	}
	if err := r.Cancel(ctx, ref); err != nil {
		t.Errorf("cancel is idempotent: %v", err)
	}
}
