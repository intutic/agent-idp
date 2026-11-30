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
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M61b (provider hub, part 3): a ModelPool on an aibrix ServingClass with kvCache offloads its KV
// cache to host memory through AIBrix's connector in vLLM. GPU only (the connector's transfers
// are CUDA's): run on the GKE serving lane with E2E_SERVING_ACCELERATOR=gpu-l4.
var _ = Describe("M61b: [nightly] KV cache offloading on an aibrix ServingClass", Ordered, func() {
	const (
		ns    = "e2e-m61b"
		class = "e2e-m61b-kvcache"
		pool  = "kv-pool"
		curl  = "e2e-m61b-curl"
	)
	accelerator := os.Getenv("E2E_SERVING_ACCELERATOR")
	engineImage := cmp.Or(os.Getenv("E2E_KVCACHE_ENGINE_IMAGE"), "aibrix/vllm-openai:v0.10.2-aibrix-v0.5.0-nixl-0.7.1-20251123")
	get := func(kind, name, path string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "--ignore-not-found", "-o", "jsonpath="+path))
		return strings.TrimSpace(out)
	}
	engineLogs := func() string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/"+pool+"-standalone", "-c", "vllm", "--tail=-1"))
		return out
	}

	BeforeAll(func() {
		if accelerator == "" {
			Skip("AIBrix's KV cache connector runs on a GPU: set E2E_SERVING_ACCELERATOR on a GPU lane (hack/serving/bootstrap-serving-gke.sh)")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: %[2]s}
spec: {provider: aibrix, aibrix: {kvCache: {engineImage: %[3]q, hostMemoryGiB: 2}}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen-base, namespace: %[1]s}
spec: {source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}, format: safetensors}
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers: [{name: curl, image: "curlimages/curl:8.10.1", command: ["sh", "-c", "sleep 7200"]}]
`, ns, class, engineImage, curl))
		Eventually(func(g Gomega) {
			g.Expect(get("modelartifact", "qwen-base", "{.status.phase}")).To(Equal("Ready"))
		}, 15*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "get", "servingclass", class, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(strings.TrimSpace(out)).To(Equal("True"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,deployments,pods", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nengine:\n%s\n", out, engineLogs())
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "servingclass", class, "--ignore-not-found"))
	})

	It("serves the pool on AIBrix's engine and sends its KV blocks to host memory", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-base
  hardware: {accelerator: %[4]s, count: 1}
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm, className: %[3]s}
`, ns, pool, class, accelerator))
		Eventually(func(g Gomega) {
			g.Expect(get("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}`)).To(Equal("True"))
		}, 25*time.Minute, 15*time.Second).Should(Succeed())
		Expect(get("deployment", pool+"-standalone", `{.spec.template.spec.containers[?(@.name=="vllm")].image}`)).To(Equal(engineImage))
		Expect(engineLogs()).To(ContainSubstring("AIBrixOffloadingConnector is initialized"))

		By("a long prompt's blocks reaching the host-memory cache")
		endpoint := get("modelpool", pool, "{.status.servingEndpoint}")
		Expect(endpoint).NotTo(BeEmpty())
		prompt := strings.Repeat("the quick brown fox jumps over the lazy dog ", 120)
		body := fmt.Sprintf(`{"model":"qwen-0.5b","prompt":%q,"max_tokens":4}`, prompt)
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curl, "--", "curl", "-sS", "-m", "120",
			strings.TrimSuffix(endpoint, "/")+"/completions", "-H", "Content-Type: application/json", "-d", body))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(`"prompt_tokens"`), out)
		sent := regexp.MustCompile(`SEND: Num\. of ops: ([1-9][0-9]*), Total num\. of tokens: ([1-9][0-9]*)`)
		Eventually(func(g Gomega) {
			g.Expect(sent.MatchString(engineLogs())).To(BeTrue(), "the connector's periodic counters show blocks sent to host memory")
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})
})
