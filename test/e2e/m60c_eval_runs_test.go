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

// M60c (provider hub, part 3): a PipelineBinding's evaluation (spec.eval) runs as EvalRuns.
//   - an EvalRun made by hand runs the Harbor runner Job the operator renders (oracle agent, the
//     runner image's two example tasks, gVisor sandboxes of a Native service) and records the
//     runner's summary and where it uploaded the results;
//   - a webhook event starts one EvalRun through the binding's Sensor;
//   - a change to the evaluated agent starts one EvalRun per generation.
var _ = Describe("M60c: evaluation runs from a PipelineBinding", Ordered, func() {
	const (
		ns          = "e2e-m60c"
		tenant      = "e2e-m60c"
		curl        = "e2e-m60c-curl"
		pipelinesNS = "agentidp-pipelines"
		tasks       = `["-p", "/opt/agentidp-harbor/tasks", "-a", "oracle", "-n", "2"]`
	)
	get := func(kind, name, path string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o", "jsonpath="+path))
		return strings.TrimSpace(out)
	}
	runsOf := func(binding string) []string {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "evalruns", "-l", "platform.agentidp.io/pipeline-binding="+ns+"."+binding,
			"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		return strings.Fields(out)
	}
	waitSucceeded := func(run string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			phase := get("evalrun", run, "{.status.phase}")
			g.Expect(phase).NotTo(Equal("Failed"), "EvalRun %s failed: %s", run, get("evalrun", run, "{.status}"))
			g.Expect(phase).To(Equal("Succeeded"), get("evalrun", run, "{.status.conditions}"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		copyObjectStoreSecret(ns)
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: harbor, namespace: %[1]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: evals, namespace: %[1]s}
spec:
  flavor: Native
  native: {user: Root, images: ["docker.io/library/busybox:"]}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 2
  idleTTLSeconds: 600
  tenantRef: %[2]s
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.10.1", command: ["sh", "-c", "sleep 3600"]}
`, ns, tenant, curl))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curl, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(get("sandboxservice", "evals", `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pipelinebindings,evalruns,jobs,pods", "-o", "wide"))
			runs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "evalruns", "-o", "jsonpath={range .items[*]}{.metadata.name}: {.status}{\"\\n\"}{end}"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nruns:\n%s\n", out, runs)
		}
	})

	It("runs a binding's evaluation as an EvalRun and records the runner's summary", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata: {name: nightly, namespace: %[1]s}
spec:
  workflowTemplates: {}
  eval:
    sandboxServiceRef: evals
    serviceAccountName: harbor
    args: %[2]s
    results:
      url: s3://%[3]s/evals
      endpoint: http://minio.agentidp-system.svc.cluster.local:9000
      credentialsSecretRef: object-store
---
apiVersion: platform.agentidp.io/v1beta1
kind: EvalRun
metadata: {name: by-hand, namespace: %[1]s}
spec: {pipelineBindingRef: nightly}
`, ns, tasks, objectStoreBucket()))
		waitSucceeded("by-hand")
		Expect(get("evalrun", "by-hand", "{.status.job}")).To(Equal("by-hand"))
		Expect(get("evalrun", "by-hand", "{.status.summary.trials}")).To(Equal("2"))
		Expect(get("evalrun", "by-hand", "{.status.summary.meanReward}")).To(Equal("1"))
		Expect(get("evalrun", "by-hand", "{.status.summary.results[0]}")).To(Equal(fmt.Sprintf("s3://%s/evals/%s/by-hand/", objectStoreBucket(), ns)))
		Expect(get("evalrun", "by-hand", "{.metadata.ownerReferences[0].name}")).To(Equal("nightly"))
	})

	It("starts one EvalRun per webhook event", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata: {name: hook, namespace: %[1]s}
spec:
  workflowTemplates: {}
  trigger: argo-events
  events:
    webhook: {endpoint: /eval}
    target: {eval: true}
  eval:
    sandboxServiceRef: evals
    serviceAccountName: harbor
    args: %[2]s
`, ns, tasks))
		Eventually(func(g Gomega) {
			g.Expect(get("pipelinebinding", "hook", `{.status.conditions[?(@.type=="EventsReady")].status}`)).To(Equal("True"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		// As M19b: the Sensor's JetStream consumer delivers only events after it subscribes.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNS, "logs", "-l", "sensor-name=pb-"+ns+"-hook", "--tail=-1"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("Subscribing to subject"))
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
		time.Sleep(2 * time.Second)

		url := get("pipelinebinding", "hook", "{.status.webhookURL}")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curl, "--", "sh", "-c",
				fmt.Sprintf(`curl -sS -m 10 -X POST -H 'content-type: application/json' -d '{}' %s`, url)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("success"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		var runs []string
		Eventually(func(g Gomega) {
			runs = runsOf("hook")
			g.Expect(runs).To(HaveLen(1))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		waitSucceeded(runs[0])
		Expect(get("evalrun", runs[0], "{.status.summary.meanReward}")).To(Equal("1"))
		Consistently(func() []string { return runsOf("hook") }, 15*time.Second, 3*time.Second).Should(HaveLen(1), "one run for one POST")
	})

	It("starts one EvalRun per generation of an agent evaluated on change", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: candidate, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: External, external: {url: "https://candidate.invalid/"}}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  guardrails: {costCeilingUSD: "1"}
`, ns, tenant))
		Eventually(func(g Gomega) {
			g.Expect(get("managedagent", "candidate", `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata: {name: on-change, namespace: %[1]s}
spec:
  workflowTemplates: {}
  eval:
    sandboxServiceRef: evals
    serviceAccountName: harbor
    args: ["-p", "/opt/agentidp-harbor/tasks"]
    agent: {name: candidate, runOnChange: true}
`, ns))
		generation := get("managedagent", "candidate", "{.metadata.generation}")
		Eventually(func(g Gomega) {
			runs := runsOf("on-change")
			g.Expect(runs).To(HaveLen(1))
			g.Expect(get("evalrun", runs[0], "{.status.agentGeneration}")).To(Equal(generation))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("changing the agent's spec")
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "patch", "managedagent", "candidate", "--type=merge",
			"-p", `{"spec":{"guardrails":{"costCeilingUSD":"2"}}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(runsOf("on-change")).To(HaveLen(2))
			g.Expect(get("pipelinebinding", "on-change", "{.status.evalAgentGeneration}")).
				To(Equal(get("managedagent", "candidate", "{.metadata.generation}")))
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
	})
})
