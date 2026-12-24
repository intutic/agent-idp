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
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

// M68b: the efficiency report of a real pool, two vLLM CPU replicas of Qwen2.5-0.5B, with prices from
// the lane's OpenCost. Without traffic the pool is idle; with one request at a time it is not, and
// one replica would do. The report's cost is checked against what the spec asks OpenCost itself.
// Nightly, like M37b, and only on a lane with OpenCost (WITH_OPENCOST=1).
var _ = Describe("M68b: Efficiency recommendations for a pool [nightly] (an unused pool is idle, a barely used one needs one replica, and its cost is OpenCost's)", Ordered, func() {
	const (
		ns           = "e2e-m68b"
		pool         = "qwen"
		deployment   = pool + "-standalone"
		report       = "modelpool-" + pool
		stop         = "/tmp/m68b-stop"
		idleWindow   = 3 * time.Minute
		sizingWindow = 6 * time.Minute
	)
	field := func(kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "ns", "opencost")); err != nil {
			Skip("the lane has no OpenCost: bootstrap it with WITH_OPENCOST=1")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		})
		onboardNamespaceForKagent(ns, "")
		enableEfficiencyM68(idleWindow, sizingWindow)
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen-artifact, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}
  format: safetensors
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-artifact
  autoscaling: {minReplicas: 2, maxReplicas: 2, targetQueueDepth: 2}
  serving: {mode: Standalone, engine: vllm}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, ns, pool, curlPodNameM15))
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}`)).To(Equal("True"))
			g.Expect(field("deployment", deployment, "{.status.readyReplicas}")).To(Equal("2"))
		}, 30*time.Minute, 15*time.Second).Should(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifacts,modelpools,efficiencyreports,deployments,pods,networkpolicies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator log tail:\n%s\n", out)
		}
	})

	It("calls a pool without requests idle, and says that this backend cannot scale to zero", func() {
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			found := findingM68(r, platformv1beta1.FindingIdlePool)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
			g.Expect(found.Patch).To(BeEmpty())
			g.Expect(found.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "requests", Value: "0"}))
			g.Expect(r.Status.Findings).To(HaveLen(1))
		}, idleWindow+5*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("finds a barely used pool not idle but a replica too large, at the cost that OpenCost reports", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		By("one short request every few seconds, never two at once")
		load := exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "sh", "-c",
			fmt.Sprintf(`while [ ! -f %s ]; do curl -s -m 60 -o /dev/null http://%s.%s.svc.cluster.local:8000/v1/chat/completions -H 'Content-Type: application/json' -d '{"model":"qwen-0.5b","messages":[{"role":"user","content":"Say yes."}],"max_tokens":4}'; sleep 5; done`,
				stop, deployment, ns))
		Expect(load.Start()).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "touch", stop))
			_ = load.Wait()
		})
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			g.Expect(evaluatedM68(r)).To(HavePrefix("True/"))
			g.Expect(findingM68(r, platformv1beta1.FindingIdlePool)).To(BeNil())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("once it has been up for the sizing window, one replica is enough")
		var r platformv1beta1.EfficiencyReport
		var found *platformv1beta1.EfficiencyFinding
		Eventually(func(g Gomega) {
			r = efficiencyReportM68(g, ns, report)
			found = findingM68(r, platformv1beta1.FindingOverProvisionedReplicas)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
		}, sizingWindow+3*time.Minute, 5*time.Second).Should(Succeed())
		Expect(found.Patch).To(MatchJSON(`{"spec":{"autoscaling":{"minReplicas":1}}}`))

		By("the pool costs what OpenCost says its two pods cost")
		out, err := utils.Run(exec.Command("kubectl", "get", "--raw", fmt.Sprintf(
			"/api/v1/namespaces/opencost/services/opencost:9003/proxy/allocation?window=%dm&aggregate=pod&accumulate=true", int(idleWindow.Minutes()))))
		Expect(err).NotTo(HaveOccurred())
		var allocation struct {
			Data []map[string]struct{ TotalCost float64 }
		}
		Expect(json.Unmarshal([]byte(out), &allocation)).To(Succeed())
		Expect(allocation.Data).To(HaveLen(1))
		var cost float64
		pods := 0
		for name, row := range allocation.Data[0] {
			if strings.HasPrefix(name, deployment+"-") {
				cost += row.TotalCost
				pods++
			}
		}
		Expect(pods).To(Equal(2))
		Expect(r.Status.CostSource).To(Equal(platformv1beta1.EfficiencyCostSource("OpenCost")))
		Expect(r.Status.MonthlyCost).NotTo(BeNil())
		monthly := cost / idleWindow.Hours() * 730
		Expect(r.Status.MonthlyCost.AsApproximateFloat64()).To(BeNumerically("~", monthly, monthly/4))

		By("its tokens cost what the pool does, far more than the same ones from a model at a dollar per billion")
		// LiteLLM's own pod has the key.
		litellm := func(path, body string) {
			GinkgoHelper()
			_, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deploy/litellm", "-c", "litellm", "--", "python3", "-c", `
import os, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:4000" + sys.argv[1], sys.argv[2].encode(),
    {"Content-Type": "application/json", "Authorization": "Bearer " + os.environ["LITELLM_MASTER_KEY"]}), timeout=30).read()`, path, body))
			Expect(err).NotTo(HaveOccurred())
		}
		litellm("/model/new", `{"model_name":"m68b-cheap","litellm_params":{"model":"openai/m68b-cheap","api_base":"http://127.0.0.1:1/v1","api_key":"none",
"input_cost_per_token":1e-9,"output_cost_per_token":1e-9},"model_info":{"id":"m68b-cheap"}}`)
		DeferCleanup(func() { litellm("/model/delete", `{"id":"m68b-cheap"}`) })
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "annotate", "modelpool", pool, platformv1beta1.AnnotationCompareModel+"=m68b-cheap"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			g.Expect(r.Status.CostPerMillionTokens).NotTo(BeNil())
			costlier := findingM68(r, platformv1beta1.FindingCostlierThanExternal)
			g.Expect(costlier).NotTo(BeNil(), "%+v", r.Status.Findings)
			g.Expect(costlier.Patch).To(BeEmpty())
			g.Expect(costlier.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "externalModel", Value: "m68b-cheap"}))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("the finding goes when its patch is applied")
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "patch", "modelpool", pool, "--type", "merge", "-p", found.Patch))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			g.Expect(evaluatedM68(r)).To(HavePrefix("True/"), "judged, and found well")
			g.Expect(findingM68(r, platformv1beta1.FindingOverProvisionedReplicas)).To(BeNil())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
