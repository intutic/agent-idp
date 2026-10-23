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

// M36b: request objectives on an InferencePool pool. One real vLLM CPU replica of Qwen2.5-0.5B
// declares two routing.objectives, critical (priority 10) and batch (-1, sheddable). The operator
// renders an llm-d InferenceObjective for each on the pool's InferencePool and registers each in
// the model router as a model of its own whose requests name it. Requests through either model are
// served; with the replica saturated by critical requests, the endpoint picker refuses batch
// requests while it keeps serving critical ones. Nightly, like M36.
var _ = Describe("M36b: request objectives [nightly] (a pool's routing.objectives become llm-d InferenceObjectives the endpoint picker enforces)", Ordered, func() {
	const (
		testNamespace   = "e2e-m36b"
		artifactName    = "qwen-artifact"
		pool            = "qwen"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		router          = "http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions"
		loadStop        = "/tmp/m36b-stop"
	)
	model := func(objective string) string { return "pool-" + testNamespace + "-" + pool + "-" + objective }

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
	// chat sends one completion through the router and returns the HTTP status and body.
	chat := func(key, modelName string, maxTokens int) (int, string) {
		code, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "300",
			"-o", "/tmp/out", "-w", "%{http_code}", "-X", "POST", router, "-H", "Content-Type: application/json", "-H", "Authorization: Bearer "+key,
			"-d", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Count slowly. %d"}],"max_tokens":%d}`, modelName, time.Now().UnixNano(), maxTokens)))
		Expect(err).NotTo(HaveOccurred())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
		status, _ := strconv.Atoi(strings.TrimSpace(code))
		return status, out
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "inferenceobjectives.llm-d.ai")); err != nil {
			Skip("llm-d's InferenceObjective CRD is not installed (hack/kind/bootstrap.sh step 7): " + err.Error())
		}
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
			for _, kind := range []string{"modelpools", "inferencepools", "inferenceobjectives.llm-d.ai", "pods"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "platform.agentidp.io/endpoint-picker", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "endpoint picker logs:\n%s\n", out)
		}
	})

	It("renders each objective on the pool's InferencePool and serves requests through each objective's model", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  serving: {mode: Standalone, engine: vllm}
  routing:
    mode: InferencePool
    objectives:
    - {name: critical, priority: 10}
    - {name: batch, priority: -1}
`, pool, testNamespace, artifactName))
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}/{.status.conditions[?(@.type=="InferencePoolRouted")].status}`)).To(Equal("True/True"))
			g.Expect(field("modelpool", pool, "{.status.objectives}")).To(Equal(`["critical","batch"]`))
			g.Expect(field("modelpool", pool, "{.status.servingEndpoint}")).To(HavePrefix(gatewayEndpoint))
		}, 20*time.Minute, 15*time.Second).Should(Succeed())
		Expect(field("inferenceobjectives.llm-d.ai", pool+"-batch", "{.spec.priority}/{.spec.poolRefs[0].name}")).To(Equal("-1/" + pool))
		Expect(field("inferenceobjectives.llm-d.ai", pool+"-critical", "{.spec.priority}/{.spec.poolRefs[0].name}")).To(Equal("10/" + pool))

		key := masterKey()
		for _, objective := range []string{"critical", "batch"} {
			status, out := chat(key, model(objective), 8)
			Expect(status).To(Equal(200), "%s: %s", objective, out)
			Expect(out).To(ContainSubstring(`"role":"assistant"`))
		}
	})

	It("refuses sheddable requests while the replica is saturated, and keeps serving critical ones", func() {
		key := masterKey()
		By("sixteen clients hold the one replica busy with critical requests")
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Write a very long story about a lighthouse keeper."}],"max_tokens":512}`, model("critical"))
		load := fmt.Sprintf(`rm -f %[1]s; for i in $(seq 1 16); do (while [ ! -f %[1]s ]; do curl -s -m 600 -o /dev/null -X POST %[2]s -H 'Content-Type: application/json' -H 'Authorization: Bearer %[3]s' -d '%[4]s'; done) & done; wait`,
			loadStop, router, key, body)
		cmd := exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", load)
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
			_ = cmd.Wait()
		})

		By("a batch request is refused (429 or 503) while it lasts")
		Eventually(func() int {
			status, _ := chat(key, model("batch"), 8)
			return status
		}, 5*time.Minute, 5*time.Second).Should(BeElementOf(429, 503))

		By("a critical request is still served")
		status, out := chat(key, model("critical"), 8)
		Expect(status).To(Equal(200), out)
	})
})
