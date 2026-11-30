//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M19b (row 6): event-driven pipeline runs through Argo Events. A PipelineBinding with
// trigger argo-events renders an EventSource and a Sensor in the pipelines namespace; the
// Sensor's Kubernetes trigger creates an AgentWorkflow in the binding's namespace per event,
// so a calendar tick and a webhook POST each turn into a governed run of the target workflow
// (its spec, the event payload as the first step's input). A reconciler-triggered binding
// resolves its templates, lists the agents bound to it and submits the onboarding run once.
// Deleting a binding removes the cross-namespace objects (no owner reference can).
//
// Assumes hack/kind/bootstrap.sh stood up the dev cluster with Argo Events installed and the
// chart's EventBus + sensor ServiceAccount rendered (argoEvents.enabled).
var _ = Describe("M19b: Argo Events (a calendar tick and a webhook POST each start a governed AgentWorkflow; reconciler bindings resolve templates and onboard once; delete cleans up across namespaces)", Ordered, func() {
	const (
		testNamespace = "e2e-m19b"
		pipelinesNS   = "agentidp-pipelines"
		apiKeySecret  = "m19b-gateway-key"
		agentName     = "worker"
		targetName    = "event-target"
		curlPod       = "e2e-m19b-curl"
		bindingLabel  = "platform.agentidp.io/pipeline-binding"
	)

	BeforeAll(func() {
		By("creating the test namespace, the provider key and the GuardrailPolicy the agent needs for a guardian")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: default-guardrails
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
`, testNamespace))

		By("creating the sandboxed agent every run targets")
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-echo:dev
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
`, agentName, testNamespace, apiKeySecret))
		waitAgentReadyM19(testNamespace, agentName)

		By("creating the target AgentWorkflow the Sensors snapshot (it runs once itself, as every AgentWorkflow does)")
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: AgentWorkflow
metadata:
  name: %s
  namespace: %s
spec:
  steps:
  - name: run
    agentRef: %s
    input: "template input, replaced per event"
`, targetName, testNamespace, agentName))

		By("starting a curl pod for the webhook POST")
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.10.1
    command: ["sh", "-c", "sleep 3600"]
`, curlPod, testNamespace))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "delete", "workflows", "-l", "platform.agentidp.io/owner-kind=PipelineBinding", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pipelinebindings,agentworkflows", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M19b objects:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "get", "eventsources,sensors,eventbus,pods"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M19b pipelines namespace:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "logs", "-l", "sensor-name=pb-"+testNamespace+"-webhook", "--tail=30"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M19b webhook sensor logs:\n%s\n", out)
		}
	})

	// runsFor lists the AgentWorkflows the Sensor created for a binding: "<name>\t<phase>\t<input>" lines.
	runsFor := func(binding string) []string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflows",
			"-l", bindingLabel+"="+testNamespace+"."+binding,
			"-o", `jsonpath={range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.steps[0].input}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		var lines []string
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if l != "" {
				lines = append(lines, l)
			}
		}
		return lines
	}
	waitEventsReady := func(binding string) {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pipelinebinding", binding,
				"-o", `jsonpath={.status.conditions[?(@.type=="EventsReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("True"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		// The Sensor subscribes to the EventBus only once its pod runs; a tick before that is lost.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "get", "pods",
				"-l", "sensor-name=pb-"+testNamespace+"-"+binding,
				"-o", `jsonpath={.items[*].status.containerStatuses[0].ready}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("true"))
		}, 120*time.Second, 3*time.Second).Should(Succeed())
		// Ready is not subscribed: the Sensor's JetStream consumer is created after the container
		// is ready, with DeliverNew, so a POST in between is accepted and dropped (found in
		// e2e-fast, 2026-11-29). The Sensor logs this line just before it subscribes.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "logs",
				"-l", "sensor-name=pb-"+testNamespace+"-"+binding, "--tail=-1"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("Subscribing to subject"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		time.Sleep(2 * time.Second) // the consumer exists a moment after that line
	}

	It("starts a governed AgentWorkflow on every calendar tick, with the tick time as the step input", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata:
  name: calendar
  namespace: %s
spec:
  trigger: argo-events
  workflowTemplates: {}
  events:
    calendar:
      schedule: "*/1 * * * *"
    target:
      workflowRef: %s
`, testNamespace, targetName))
		waitEventsReady("calendar")

		By("waiting for a tick to create a run and that run to succeed through the gateway")
		Eventually(func(g Gomega) {
			runs := runsFor("calendar")
			g.Expect(runs).NotTo(BeEmpty())
			succeeded := false
			for _, r := range runs {
				fields := strings.Split(r, "\t")
				g.Expect(fields).To(HaveLen(3))
				g.Expect(fields[2]).To(HavePrefix("20"), "the calendar tick's time is the step input: %q", fields[2])
				g.Expect(fields[1]).NotTo(Equal("Failed"), "run %s failed", fields[0])
				succeeded = succeeded || fields[1] == "Succeeded"
			}
			g.Expect(succeeded).To(BeTrue(), "no run has succeeded yet: %v", runs)
		}, 4*time.Minute, 5*time.Second).Should(Succeed())

		By("checking the binding reports the rendered objects")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pipelinebinding", "calendar",
			"-o", `jsonpath={.status.eventSource} {.status.sensor}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(fmt.Sprintf("pb-%s-calendar pb-%s-calendar", testNamespace, testNamespace)))
	})

	It("starts a run per webhook POST, carrying the body's text as the step input", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata:
  name: webhook
  namespace: %s
spec:
  trigger: argo-events
  workflowTemplates: {}
  events:
    webhook:
      endpoint: /run
      bodyKey: text
    target:
      workflowRef: %s
`, testNamespace, targetName))
		waitEventsReady("webhook")

		url, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pipelinebinding", "webhook", "-o", "jsonpath={.status.webhookURL}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(url).To(Equal(fmt.Sprintf("http://pb-%s-webhook-eventsource-svc.%s.svc.cluster.local:12000/run", testNamespace, pipelinesNS)))

		By("POSTing to the EventSource once it answers (its pod starts after the binding renders it)")
		body := `{"text":"hello from the webhook"}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c",
				fmt.Sprintf(`curl -sS -m 10 -X POST -H 'content-type: application/json' -d '%s' %s`, body, url)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("success"))
		}, 120*time.Second, 3*time.Second).Should(Succeed())

		By("waiting for the run the POST created to succeed with the body as its input")
		Eventually(func(g Gomega) {
			runs := runsFor("webhook")
			g.Expect(runs).To(HaveLen(1), "exactly one run for one POST: %v", runs)
			fields := strings.Split(runs[0], "\t")
			g.Expect(fields[2]).To(Equal("hello from the webhook"))
			g.Expect(fields[1]).To(Equal("Succeeded"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("resolves templates, lists bound agents and submits the onboarding run once (trigger reconciler)", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata:
  name: onboarding
  namespace: %s
spec:
  trigger: reconciler
  workflowTemplates:
    onboarding: aidp-model-onboarding
    finetune: aidp-finetune-export-publish
`, testNamespace))
		By("binding the agent to it — a dangling reference is refused at admission")
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "managedagent", agentName,
			"--type=merge", "-p", `{"spec":{"pipelineBindingRef":"no-such-binding"}}`))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("pipelineBindingRef"))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "managedagent", agentName,
			"--type=merge", "-p", `{"spec":{"pipelineBindingRef":"onboarding"}}`))
		Expect(err).NotTo(HaveOccurred())

		var run string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pipelinebinding", "onboarding", "-o",
				`jsonpath={.status.conditions[?(@.type=="TemplatesResolved")].status} {.status.conditions[?(@.type=="OnboardingSubmitted")].status} {.status.boundAgents[*]} {.status.onboardingRun}`))
			g.Expect(err).NotTo(HaveOccurred())
			fields := strings.Fields(out)
			g.Expect(fields).To(HaveLen(4), "status: %q", out)
			g.Expect(fields[:3]).To(Equal([]string{"True", "True", agentName}))
			run = fields[3]
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("checking exactly one Workflow was submitted for the binding")
		out, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "get", "workflows",
			"-l", "platform.agentidp.io/owner-kind=PipelineBinding,platform.agentidp.io/owner-name=onboarding",
			"-o", `jsonpath={.items[*].metadata.name}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(out)).To(Equal([]string{run}))
	})

	It("removes the EventSource, Sensor and sensor Role when the binding is deleted", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "pipelinebinding", "calendar", "webhook", "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "get", "eventsources,sensors",
				"-l", bindingLabel, "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
			out, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "roles,rolebindings",
				"-l", bindingLabel, "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})
})
