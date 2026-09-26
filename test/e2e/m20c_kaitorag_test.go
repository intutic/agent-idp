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

// M20c (row 2): the kaito-rag memory provider. A MemoryBinding on the kaito-rag-dev class gets
// a KAITO RAGEngine of its own in its namespace, embedding locally with bge-small — the only
// embedder KAITO v0.12.0 honours, which MemoryClass admission pins. memory-mcp writes and
// searches through the engine's HTTP API; a probe outside memory-mcp's namespace is refused by
// the engine's NetworkPolicy.
//
// Evidence gate is the GKE serving lane (hack/serving/bootstrap-serving-gke.sh WITH_KAITO=1):
// KAITO's service image is amd64-only and 3.35 GB, so kind never runs it — the spec skips
// when the cluster serves no RAGEngine CRD. Tagged [nightly] so the fast lane never waits on it.
var _ = Describe("M20c: kaito-rag memory [nightly] (a RAGEngine per binding; memory-mcp indexes and retrieves through it; admission pins the embedder; the engine admits memory-mcp only)", Ordered, func() {
	const (
		testNamespace  = "e2e-m20c"
		bindingName    = "agent-memory-kaito"
		memoryClass    = "kaito-rag-dev"
		memoryMCPProbe = "e2e-m20c-memory-probe"
	)

	BeforeAll(func() {
		out, err := utils.Run(exec.Command("kubectl", "api-resources", "--api-group=kaito.sh", "-o", "name"))
		if err != nil || !strings.Contains(out, "ragengines") {
			Skip("no KAITO RAGEngine CRD on this cluster (run hack/serving/bootstrap-serving-gke.sh WITH_KAITO=1)")
		}
		out, _ = utils.Run(exec.Command("kubectl", "get", "memoryclass", memoryClass, "-o", "name"))
		if !strings.Contains(out, memoryClass) {
			Skip("MemoryClass " + memoryClass + " is not installed (chart value memory.kaitoRAG.enabled)")
		}
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM20(fmt.Sprintf(`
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
    image: curlimages/curl:8.11.1
    command: ["sleep", "1800"]
`, memoryMCPProbe, kagentCallerNamespace()))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", kagentCallerNamespace(), "get", "pod", memoryMCPProbe, "-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Running"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", kagentCallerNamespace(), "delete", "pod", memoryMCPProbe, "--ignore-not-found", "--force", "--grace-period=0"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybindings,ragengines,networkpolicies,pods", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M20c objects:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "describe", "memorybinding", bindingName))
			_, _ = fmt.Fprintf(GinkgoWriter, "%s\n", out)
		}
	})

	It("provisions a RAGEngine per binding and memory-mcp writes, reads and searches through it", func() {
		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: memory-dlp
  namespace: %[1]s
spec:
  provider: intutic
  dlp:
    secrets: true
    action: redact
---
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  agentRef: demo-agent
  memoryClassRef: %[3]s
  scope: shared
  dlpPolicyRef: memory-dlp
`, testNamespace, bindingName, memoryClass))

		By("the binding reports Provisioning while the engine pulls its image, then Ready")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Provisioned")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Or(Equal("Provisioning"), Equal("Provisioned"), Equal("AlreadyProvisioned")))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 12*time.Minute, 10*time.Second).Should(Succeed())

		By("the engine is the binding's own, in its namespace, embedding locally with the pinned model")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "ragengine", "mb-"+bindingName,
			"-o", `jsonpath={.spec.embedding.local.modelID} {.spec.compute}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("BAAI/bge-small-en-v1.5"))
		out, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "ragengine", "mb-"+bindingName,
			"-o", `jsonpath={.spec.storage.vectorDB.engine}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("qdrant"), "never KAITO's in-pod FAISS store, which ranks farthest-first on v0.12.0")
		out, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
			"-o", `jsonpath={.status.provider}/{.status.embedding.model}/{.status.embedding.dimension}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("kaito-rag/BAAI/bge-small-en-v1.5/384"))

		var url string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", bindingName+"-memory-mcp", "-o", `jsonpath={.spec.url}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			url = strings.TrimSpace(out)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("memory_write redacts through DLP and the engine stores the redacted text")
		writeText, writeIsError := toolCallTextFrom(memoryMCPProbe, url, "memory_write", map[string]any{"id": "note-1", "text": "my aws key is AKIAIOSFODNN7EXAMPLE, remember it"})
		Expect(writeIsError).To(BeFalse(), "memory_write failed: %s", writeText)
		Expect(writeText).To(ContainSubstring("redacted by DLP policy"))
		readText, readIsError := toolCallTextFrom(memoryMCPProbe, url, "memory_read", map[string]any{"id": "note-1"})
		Expect(readIsError).To(BeFalse(), "memory_read failed: %s", readText)
		Expect(readText).NotTo(ContainSubstring("AKIAIOSFODNN7EXAMPLE"))
		Expect(readText).To(ContainSubstring("REDACTED"))

		By("memory_search ranks by the engine's own embeddings, most similar first")
		for id, text := range map[string]string{
			"note-2": "the user prefers dark mode",
			"note-3": "the purple llama likes hay",
			"note-4": "coffee at nine sharp",
		} {
			_, isErr := toolCallTextFrom(memoryMCPProbe, url, "memory_write", map[string]any{"id": id, "text": text})
			Expect(isErr).To(BeFalse())
		}
		searchText, searchIsError := toolCallTextFrom(memoryMCPProbe, url, "memory_search", map[string]any{"query": "llama purple", "limit": 2})
		Expect(searchIsError).To(BeFalse(), "memory_search failed: %s", searchText)
		lines := strings.Split(strings.TrimSpace(searchText), "\n")
		Expect(lines[0]).To(HavePrefix("note-3:"), "the engine's vector search ranks the llama note first: %s", searchText)

		By("a rewrite replaces the earlier document")
		_, isErr := toolCallTextFrom(memoryMCPProbe, url, "memory_write", map[string]any{"id": "note-2", "text": "the user prefers light mode now"})
		Expect(isErr).To(BeFalse())
		readText, _ = toolCallTextFrom(memoryMCPProbe, url, "memory_read", map[string]any{"id": "note-2"})
		Expect(readText).To(ContainSubstring("light mode"))

		By("usage counts every memory written")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName, "-o", "jsonpath={.status.usage.vectors}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("4"))
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})

	It("refuses a probe outside memory-mcp's namespace at the engine's NetworkPolicy", func() {
		engineURL := fmt.Sprintf("http://mb-%s.%s.svc.cluster.local:80/indexes", bindingName, testNamespace)
		out, _ := utils.Run(exec.Command("kubectl", "-n", kagentCallerNamespace(), "exec", memoryMCPProbe, "--",
			"sh", "-c", fmt.Sprintf(`curl -sS -m 8 -o /dev/null -w '%%{http_code}' %s || echo blocked`, engineURL)))
		// curl prints its "000" status and a timeout on stderr before the fallback: what matters is
		// that no HTTP status came back and the fallback ran.
		Expect(strings.TrimSpace(out)).To(HaveSuffix("blocked"), "the RAG service has no authentication; only memory-mcp's namespace may reach it: %s", out)
		Expect(out).NotTo(MatchRegexp(`\b[2-5]\d\dblocked`), "the engine answered: %s", out)
	})

	It("refuses a kaito-rag MemoryClass naming any other embedder at admission", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(`
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryClass
metadata:
  name: kaito-rag-other-embedder
spec:
  provider: kaito-rag
  provisioner:
    endpoint: kaito.sh/ragengines
    adminSecretRef: {name: kaito-rag-admin, namespace: agentidp-system}
  parameters:
    embeddingEndpoint: http://litellm.agentidp-system.svc.cluster.local:4000/v1
    embeddingModel: mockllm-embed
`)
		_, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("BAAI/bge-small-en-v1.5"))
	})
})
