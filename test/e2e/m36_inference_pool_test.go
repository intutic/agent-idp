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
	"encoding/base64"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M36: a ModelPool in routing.mode InferencePool (AOS section 05, Q2). Real vLLM CPU replicas of
// Qwen2.5-0.5B in a tenant namespace under its default-deny; the operator renders the
// InferencePool, llm-d's endpoint picker, and the pool's route on the shared Gateway guarded by
// a key only the model router holds. The router reaches the pool there once the path is whole:
// requests spread across both replicas, a call without the key is refused, an agent pinned to the
// pool answers through it, and a weighted canary pool takes its share of the primary's traffic
// while answering to the primary's model name. Nightly: each replica downloads and compiles a
// real model.
var _ = Describe("M36: InferencePool routing [nightly] (a ModelPool behind the Gateway API Inference Extension and llm-d's endpoint picker)", Ordered, func() {
	const (
		testNamespace   = "e2e-m36"
		artifactName    = "qwen-artifact"
		primary         = "qwen"
		canary          = "qwen-next"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	routerModel := "pool-" + testNamespace + "-" + primary

	field := func(kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}
	masterKey := func() string {
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "secret", "litellm-master-key", "-o", "jsonpath={.data.key}"))
		Expect(err).NotTo(HaveOccurred())
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
		Expect(err).NotTo(HaveOccurred())
		return string(key)
	}
	// chat sends one completion through the router to model and returns the HTTP status.
	chat := func(url, auth, model string) (int, string) {
		args := []string{"-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "120", "-o", "/tmp/out", "-w", "%{http_code}",
			"-X", "POST", url, "-H", "Content-Type: application/json",
			"-d", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say hello in exactly 3 words. %d"}],"max_tokens":12}`, model, time.Now().UnixNano())}
		if auth != "" {
			args = append(args, "-H", "Authorization: Bearer "+auth)
		}
		code, err := utils.Run(exec.Command("kubectl", args...))
		Expect(err).NotTo(HaveOccurred())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
		status, _ := strconv.Atoi(strings.TrimSpace(code))
		return status, out
	}
	// served counts the completions each replica of pool has finished (vLLM's own metric).
	served := func(pool string) map[string]int {
		pods, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-l", "app="+pool+"-standalone",
			"-o", "jsonpath={.items[*].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		counts := map[string]int{}
		for _, pod := range strings.Fields(pods) {
			// From inside the replica: its NetworkPolicy admits only the router, the gateway proxy and
			// its namespace, not the API server's pod proxy.
			metrics, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", pod, "-c", "vllm", "--", "python3", "-c",
				"import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8000/metrics').read().decode())"))
			Expect(err).NotTo(HaveOccurred())
			total := 0
			for _, line := range strings.Split(metrics, "\n") {
				if strings.HasPrefix(line, "vllm:request_success_total") {
					if f := strings.Fields(line); len(f) == 2 {
						v, _ := strconv.ParseFloat(f[1], 64)
						total += int(v)
					}
				}
			}
			counts[pod] = total
		}
		return counts
	}
	routed := func(pool string) {
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}/{.status.conditions[?(@.type=="InferencePoolRouted")].status}/{.status.conditions[?(@.type=="EndpointPickerReady")].status}`)).
				To(Equal("True/True/True"))
			g.Expect(field("modelpool", pool, "{.status.servingEndpoint}")).To(Equal(fmt.Sprintf("%s/models/%s/%s/v1", gatewayEndpoint, testNamespace, pool)))
		}, 20*time.Minute, 15*time.Second).Should(Succeed())
	}
	applyPool := func(name, baseModel string, replicas int, extra string) {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: %s
  artifactRef: %s
  autoscaling: {minReplicas: %d, maxReplicas: %d, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm}
  routing:
    mode: InferencePool
%s`, name, testNamespace, baseModel, artifactName, replicas, replicas, extra))
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		// A tenant namespace: Kyverno's default-deny applies, so the picker and the replicas live
		// on the NetworkPolicies the operator gives them.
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
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, kind := range []string{"modelpools", "inferencepools", "httproutes", "agentgatewaypolicies", "pods", "networkpolicies"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "platform.agentidp.io/endpoint-picker", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "endpoint picker logs:\n%s\n", out)
		}
	})

	It("routes the router's calls through the Gateway and the picker, across both replicas, and only with the pool's key", func() {
		applyPool(primary, "qwen-0.5b", 2, "")
		routed(primary)
		Expect(field("modelpool", primary, "{.status.inferencePool}")).To(Equal(primary))

		By("the pool's route refuses anyone without the router's key")
		status, out := chat(fmt.Sprintf("%s/models/%s/%s/v1/chat/completions", gatewayEndpoint, testNamespace, primary), "", "qwen-0.5b")
		Expect(status).To(Equal(401), out)

		By("calls through the router reach both replicas, picked per request")
		before := served(primary)
		Expect(before).To(HaveLen(2))
		key := masterKey()
		for range 12 {
			status, out := chat("http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions", key, routerModel)
			Expect(status).To(Equal(200), out)
			Expect(out).To(ContainSubstring(`"role":"assistant"`))
		}
		after := served(primary)
		for pod, n := range after {
			Expect(n).To(BeNumerically(">", before[pod]), "replica %s served none of 12 calls: %v -> %v", pod, before, after)
		}
	})

	It("sends a weighted canary its share of the primary's calls, under the primary's model name", func() {
		applyPool(primary, "qwen-0.5b", 1, "")
		applyPool(canary, "qwen-0.5b-next", 1, fmt.Sprintf("    canaryOf: {modelPoolRef: %s, weightPercent: 50}\n", primary))
		routed(canary)
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", primary, `{.status.conditions[?(@.type=="CanaryRouted")].reason}`)).To(Equal("Weighted"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		key := masterKey()
		beforePrimary, beforeCanary := served(primary), served(canary)
		for range 16 {
			status, out := chat("http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions", key, routerModel)
			Expect(status).To(Equal(200), out)
		}
		sum := func(before, after map[string]int) (n int) {
			for pod, v := range after {
				n += v - before[pod]
			}
			return n
		}
		toCanary, toPrimary := sum(beforeCanary, served(canary)), sum(beforePrimary, served(primary))
		Expect(toCanary + toPrimary).To(Equal(16))
		Expect(toCanary).To(BeNumerically(">=", 3), "a 50%% canary took %d of 16", toCanary)
		Expect(toPrimary).To(BeNumerically(">=", 3), "the primary kept %d of 16", toPrimary)
	})

	It("goes back to its Service without the router losing the pool", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "modelpool", canary, "--wait=false"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "modelpool", primary, "--type=merge", "-p", `{"spec":{"routing":{"mode":"Service"}}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", primary, "{.status.inferencePool}")).To(BeEmpty())
			g.Expect(field("modelpool", primary, "{.status.servingEndpoint}")).To(HaveSuffix(":8000/v1"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "inferencepools", "-o", "name"))
		Expect(strings.TrimSpace(out)).To(BeEmpty())
		status, body := chat("http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions", masterKey(), routerModel)
		Expect(status).To(Equal(200), body)
	})
})
