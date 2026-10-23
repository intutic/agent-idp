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
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M37: a Standalone ModelPool whose maxReplicas lies above its floor scales on CPU (AOS section 05,
// Q4). Real vLLM CPU replicas of Qwen2.5-0.5B: the operator renders a HorizontalPodAutoscaler on
// the pool's Deployment and leaves spec.replicas to it; metrics-server (bootstrap, kind) serves the
// resource metrics. Sustained completions push the replica past the target, the HPA adds the
// second replica, which comes up and serves, a reconcile of the pool leaves the HPA's count alone,
// and once the load stops the pool scales back to its floor. Nightly: each replica downloads and
// compiles a real model, and scaling down waits out the HPA's five-minute stabilization window.
var _ = Describe("M37: ModelPool autoscaling [nightly] (a Standalone pool's HorizontalPodAutoscaler scales vLLM replicas with load)", Ordered, func() {
	const (
		testNamespace = "e2e-m37"
		artifactName  = "qwen-artifact"
		pool          = "qwen"
		deployment    = pool + "-standalone"
		loadStop      = "/tmp/m37-stop"
	)

	field := func(kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		By("metrics-server serves the resource metrics API the HPA reads")
		Eventually(func() error {
			_, err := utils.Run(exec.Command("kubectl", "get", "--raw", "/apis/metrics.k8s.io/v1beta1/nodes"))
			return err
		}, 3*time.Minute, 10*time.Second).Should(Succeed())

		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: %s, namespace: %s}
spec:
  source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}
  format: safetensors
---
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, artifactName, testNamespace, curlPodNameM15, testNamespace))
		Eventually(func(g Gomega) {
			g.Expect(field("modelartifact", artifactName, "{.status.phase}")).To(Equal("Ready"))
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, kind := range []string{"modelpools", "hpa", "deployments", "pods"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "describe", "hpa", deployment))
			_, _ = fmt.Fprintf(GinkgoWriter, "hpa:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "top", "pods"))
			_, _ = fmt.Fprintf(GinkgoWriter, "top:\n%s\n", out)
		}
	})

	It("adds a replica under sustained load, keeps it through the pool's reconciles, and returns to the floor when the load stops", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  autoscaling: {minReplicas: 1, maxReplicas: 2, targetQueueDepth: 4, targetCPUUtilizationPercentage: 50}
  serving: {mode: Standalone, engine: vllm}
`, pool, testNamespace, artifactName))
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}`)).To(Equal("True"))
		}, 20*time.Minute, 15*time.Second).Should(Succeed())
		Expect(field("hpa", deployment, "{.spec.scaleTargetRef.name}/{.spec.minReplicas}/{.spec.maxReplicas}")).To(Equal(deployment + "/1/2"))
		By("the HPA reads the replica's CPU, and the pool is one quiet replica before any load")
		// vLLM's CPU engine can stay above the 50% target for a while after it reports Serving
		// (measured 61% with no load, 2026-10-23), and the HPA may add a replica for it; that
		// scale-up settles back after the HPA's stabilization window. Load starts from the floor.
		Eventually(func(g Gomega) {
			util := field("hpa", deployment, "{.status.currentMetrics[0].resource.current.averageUtilization}")
			g.Expect(util).NotTo(BeEmpty())
			n, err := strconv.Atoi(util)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n).To(BeNumerically("<", 50), "the replica is quiet")
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("1"))
		}, 12*time.Minute, 15*time.Second).Should(Succeed())

		By("sustained completions from four clients push the replica past 50% CPU")
		url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8000/v1/chat/completions", deployment, testNamespace)
		body := `{"model":"qwen-0.5b","messages":[{"role":"user","content":"Write a long story about a lighthouse keeper."}],"max_tokens":256}`
		load := fmt.Sprintf(`rm -f %[1]s; for i in 1 2 3 4; do (while [ ! -f %[1]s ]; do curl -s -m 300 -o /dev/null -X POST %[2]s -H 'Content-Type: application/json' -d '%[3]s'; done) & done; wait`,
			loadStop, url, body)
		cmd := exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", load)
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
			_ = cmd.Wait()
		})

		Eventually(func(g Gomega) {
			g.Expect(field("hpa", deployment, "{.status.desiredReplicas}")).To(Equal("2"))
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("2"))
		}, 10*time.Minute, 15*time.Second).Should(Succeed())
		By("the second replica comes up and serves")
		Eventually(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.status.readyReplicas}")).To(Equal("2"))
		}, 20*time.Minute, 15*time.Second).Should(Succeed())

		By("a reconcile of the pool leaves the HPA's replica count alone")
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "annotate", "modelpool", pool, "e2e.agentidp.io/poke="+fmt.Sprint(time.Now().Unix()), "--overwrite"))
		Expect(err).NotTo(HaveOccurred())
		Consistently(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("2"))
		}, 45*time.Second, 5*time.Second).Should(Succeed())

		By("with the load stopped, the pool returns to its floor after the HPA's stabilization window")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("1"))
		}, 15*time.Minute, 20*time.Second).Should(Succeed())
	})
})
