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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/argoevents"
)

// EvalRunReconciler (part 3 of the provider hub): an EvalRun waits for what its binding's eval
// needs, renders the Harbor runner Job, and copies the runner's summary into status. No Job
// controller or kubelet runs here, so the tests write the Job's and pod's status themselves.
var _ = Describe("EvalRunReconciler", func() {
	const ns = "default"
	newReconciler := func() *EvalRunReconciler {
		return &EvalRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), RunnerImage: "ghcr.io/intutic/harbor-runner:test"}
	}
	reconcileRun := func(name string) *platformv1beta1.EvalRun {
		_, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.EvalRun{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}
	started := func(run *platformv1beta1.EvalRun) *metav1.Condition {
		for i := range run.Status.Conditions {
			if run.Status.Conditions[i].Type == conditionEvalRunStarted {
				return &run.Status.Conditions[i]
			}
		}
		return nil
	}
	finishJob := func(name string, ok bool, message string) {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, job)).To(Succeed())
		now := metav1.Now()
		job.Status.StartTime = &now
		if ok {
			job.Status.CompletionTime, job.Status.Succeeded = &now, 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
			}
		} else {
			job.Status.Failed = 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
			}
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: ns, Labels: map[string]string{"job-name": name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: evalRunnerContainer, Image: "x"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: evalRunnerContainer, Image: "x",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: message}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	It("waits for its binding and service, runs the Job, reads the summary and prunes old runs", func() {
		suffix := randSuffix()
		binding := "evals-" + suffix
		older := &platformv1beta1.EvalRun{
			ObjectMeta: metav1.ObjectMeta{Name: "older-" + suffix, Namespace: ns, Labels: map[string]string{argoevents.LabelBinding: ns + "." + binding}},
			Spec:       platformv1beta1.EvalRunSpec{PipelineBindingRef: binding},
		}
		Expect(k8sClient.Create(ctx, older)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, older) })
		older.Status.Phase = platformv1beta1.EvalRunSucceeded
		Expect(k8sClient.Status().Update(ctx, older)).To(Succeed())
		time.Sleep(1100 * time.Millisecond) // creation timestamps have a second's resolution
		run := &platformv1beta1.EvalRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-" + suffix, Namespace: ns},
			Spec:       platformv1beta1.EvalRunSpec{PipelineBindingRef: binding},
		}
		Expect(k8sClient.Create(ctx, run)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, run) })

		By("waiting for the binding")
		got := reconcileRun(run.Name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.EvalRunPending))
		Expect(started(got).Reason).To(Equal("BindingNotFound"))

		agent := newTestManagedAgent("eval-agent-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, agent) })
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: binding, Namespace: ns},
			Spec: platformv1beta1.PipelineBindingSpec{Eval: &platformv1beta1.PipelineBindingEval{
				SandboxServiceRef: "svc-" + suffix, ServiceAccountName: "harbor",
				Args:         []string{"-p", "/opt/agentidp-harbor/tasks", "-n", "2"},
				Agent:        &platformv1beta1.PipelineBindingEvalAgent{Name: agent.Name, Method: "Bridge"},
				Results:      &platformv1beta1.PipelineBindingEvalResults{URL: "s3://models/evals", Endpoint: "http://minio:9000", CredentialsSecretRef: "store-" + suffix},
				Env:          []corev1.EnvVar{{Name: "AGENTIDP_REPLAY_BUDGET_USD", Value: "2"}},
				HistoryLimit: 1,
			}},
		}
		Expect(k8sClient.Create(ctx, pb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pb) })

		By("waiting for a Native service that admits the runner")
		got = reconcileRun(run.Name)
		Expect(started(got).Reason).To(Equal("SandboxServiceNotFound"))
		Expect(metav1.IsControlledBy(got, pb)).To(BeTrue(), "the binding owns its runs")
		Expect(got.Labels).To(HaveKeyWithValue(argoevents.LabelBinding, ns+"."+binding))
		svc := &platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: "svc-" + suffix, Namespace: ns},
			Spec: platformv1beta1.SandboxServiceSpec{Flavor: platformv1beta1.SandboxServiceFlavorNative, Callers: []string{ns},
				Native: &platformv1beta1.SandboxServiceNative{Images: []string{"docker.io/alexgshaw/"}},
				Auth:   &platformv1beta1.SandboxServiceAuth{ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: ns, Name: "someone-else"}}}}}
		Expect(k8sClient.Create(ctx, svc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, svc) })
		Expect(started(reconcileRun(run.Name)).Reason).To(Equal("ServiceAccountNotAdmitted"))
		svc.Spec.Auth.ServiceAccounts = append(svc.Spec.Auth.ServiceAccounts, platformv1beta1.SandboxServiceAccount{Namespace: ns, Name: "harbor"})
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		Expect(started(reconcileRun(run.Name)).Reason).To(Equal("ResultsSecretNotFound"))
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "store-" + suffix, Namespace: ns}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })

		By("rendering the runner Job")
		got = reconcileRun(run.Name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.EvalRunRunning))
		Expect(got.Status.Job).To(Equal(run.Name))
		Expect(got.Status.AgentGeneration).To(Equal(agent.Generation))
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, job)).To(Succeed())
		Expect(metav1.IsControlledBy(job, got)).To(BeTrue())
		pod := job.Spec.Template.Spec
		Expect(job.Spec.Template.Labels).To(HaveKeyWithValue(evalRunnerLabel, "true"))
		Expect(pod.ServiceAccountName).To(Equal("harbor"))
		Expect(*pod.AutomountServiceAccountToken).To(BeFalse())
		c := pod.Containers[0]
		Expect(c.Image).To(Equal("ghcr.io/intutic/harbor-runner:test"))
		Expect(c.Args).To(Equal([]string{"-p", "/opt/agentidp-harbor/tasks", "-n", "2", "--job-name", run.Name}))
		env := map[string]corev1.EnvVar{}
		for _, e := range c.Env {
			env[e.Name] = e
		}
		Expect(env["AGENTIDP_SANDBOX_URL"].Value).To(Equal("http://svc-" + suffix + "-sandbox-server.default.svc.cluster.local"))
		Expect(env["AGENTIDP_BRIDGE_AGENT"].Value).To(Equal(agent.Name))
		Expect(env).NotTo(HaveKey("AGENTIDP_REPLAY_AGENT"))
		Expect(env["AGENTIDP_RESULTS_URL"].Value).To(Equal("s3://models/evals"))
		Expect(env["AWS_ENDPOINT_URL"].Value).To(Equal("http://minio:9000"))
		Expect(env["AWS_SECRET_ACCESS_KEY"].ValueFrom.SecretKeyRef.Name).To(Equal("store-" + suffix))
		Expect(env["AGENTIDP_REPLAY_BUDGET_USD"].Value).To(Equal("2"))
		Expect(pod.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience).To(Equal("agentidp-sandbox"))

		By("holding while the Job runs, then copying the runner's summary")
		Expect(reconcileRun(run.Name).Status.Phase).To(Equal(platformv1beta1.EvalRunRunning))
		finishJob(run.Name, true, `{"trials": 2, "rewarded": 2, "errors": 0, "meanReward": 1.0, "rewardSEM": 0.0, "harborExitCode": 0, "results": ["s3://models/evals/default/x/"]}`)
		got = reconcileRun(run.Name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.EvalRunSucceeded))
		Expect(got.Status.CompletionTime).NotTo(BeNil())
		Expect(*got.Status.Summary).To(Equal(platformv1beta1.EvalRunSummary{
			Trials: 2, Rewarded: 2, MeanReward: "1", RewardSEM: "0", Results: []string{"s3://models/evals/default/x/"}}))

		By("pruning the binding's history to its limit, newest first")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: older.Name}, &platformv1beta1.EvalRun{}))).
			To(BeTrue(), "historyLimit 1 keeps only the newest finished run")
	})

	It("fails a run whose Job failed or vanished, keeping what the runner said", func() {
		suffix := randSuffix()
		run := &platformv1beta1.EvalRun{
			ObjectMeta: metav1.ObjectMeta{Name: "fail-" + suffix, Namespace: ns},
			Spec:       platformv1beta1.EvalRunSpec{PipelineBindingRef: "absent-" + suffix},
		}
		Expect(k8sClient.Create(ctx, run)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, run) })
		job := buildEvalJob(run, &platformv1beta1.PipelineBindingEval{SandboxServiceRef: "s", ServiceAccountName: "harbor", Args: []string{"--job-name=mine"}}, "img")
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"--job-name=mine"}), "a job name in args is kept")
		Expect(k8sClient.Create(ctx, job)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, job) })
		run.Status.Job, run.Status.Phase = job.Name, platformv1beta1.EvalRunRunning
		Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())

		finishJob(job.Name, false, `{"trials": 1, "rewarded": 0, "errors": 1, "meanReward": null, "rewardSEM": null, "uploadError": "NoSuchBucket: models"}`)
		got := reconcileRun(run.Name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.EvalRunFailed))
		Expect(got.Status.Summary.Errors).To(Equal(int32(1)))
		Expect(got.Status.Summary.MeanReward).To(BeEmpty())
		Expect(got.Status.Summary.Message).To(Equal("results not uploaded: NoSuchBucket: models"))
	})

	It("reads the runner's summary line", func() {
		s := parseEvalSummary(`{"trials": 3, "rewarded": 3, "errors": 1, "meanReward": 0.6666666666666666, "rewardSEM": 0.3333333333333333, "exceptions": ["AgentTimeoutError: took too long"]}`)
		Expect(s.MeanReward).To(Equal("0.6666666666666666"))
		Expect(s.Message).To(Equal("AgentTimeoutError: took too long"))
		Expect(parseEvalSummary("Traceback (most recent call last)").Message).To(HavePrefix("unreadable runner summary: Traceback"))
	})
})
