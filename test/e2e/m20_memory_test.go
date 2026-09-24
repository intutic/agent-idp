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

	"github.com/intutic/agent-idp/test/utils"
)

// M20's milestone-closing scenario (D16): a real MemoryBinding provisions a real
// least-privilege schema/role against the chart's own dev pgvector-enabled Postgres
// (charts/agent-idp/templates/memory/pgvector-postgres.yaml), reachable as an ordinary MCP
// tool (cmd/memory-mcp) through the RemoteMCPServer MemoryBindingReconciler wires
// automatically. Exercised directly against memory-mcp's own path-scoped endpoint (POST
// /mcp/{namespace}/{binding}) from a pod in the "kagent" namespace — the one source
// templates/networkpolicy/memory.yaml's own ingress rule allows, matching memory-mcp's
// real consumer (kagent's own tool-calling runtime, not an agent's sandbox pod directly;
// see pkg/kagent.BuildRemoteMCPServer's own doc) — rather than through a live agent's own
// LLM tool-calling loop, which would only prove kagent's OWN RemoteMCPServer plumbing
// (already covered by M13's own e2e gate), not this milestone's actual new surface.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster (pgvector
// Postgres, the pgvector-dev MemoryClass, and memory-mcp all present).
var _ = Describe("M20: memory (agent writes/reads via memory MCP tool; DLP redacts secret on write; quota exceeded degrades; residency-mismatched binding denied)", Ordered, func() {
	const (
		testNamespace  = "e2e-m20"
		memoryMCPProbe = "e2e-m20-mcp-probe"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		By("creating the probe pod in the kagent namespace — memory-mcp's own real ingress source")
		applyManifestM20(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.11.1
    command: ["sleep", "600"]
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
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"memorybindings,memoryclasses,remotemcpservers,guardrailpolicies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M20 objects:\n%s\n", out)
		}
	})

	mcpCall := func(url, method string, params any) map[string]any {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params})
		Expect(err).NotTo(HaveOccurred())
		out, err := utils.Run(exec.Command("kubectl", "-n", kagentCallerNamespace(), "exec", memoryMCPProbe, "--",
			"curl", "-sS", "-X", "POST", url, "-H", "Content-Type: application/json", "-d", string(body)))
		Expect(err).NotTo(HaveOccurred())
		var resp map[string]any
		Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed(), "response was not valid JSON: %s", out)
		return resp
	}

	toolCallText := func(url, tool string, args map[string]any) (string, bool) {
		resp := mcpCall(url, "tools/call", map[string]any{"name": tool, "arguments": args})
		result := resp["result"].(map[string]any)
		content := result["content"].([]any)[0].(map[string]any)
		return content["text"].(string), result["isError"].(bool)
	}

	It("provisions real storage, and an agent writes/reads through the memory MCP tool with DLP redacting a secret on write", func() {
		bindingName := "agent-memory"
		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: memory-dlp
  namespace: %s
spec:
  provider: intutic
  dlp:
    secrets: true
    action: redact
---
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: demo-agent
  memoryClassRef: pgvector-dev
  scope: shared
  dlpPolicyRef: memory-dlp
`, testNamespace, bindingName, testNamespace))

		By("waiting for the binding to provision and reach Ready")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the per-binding RemoteMCPServer was wired automatically")
		var url string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", bindingName+"-memory-mcp",
				"-o", `jsonpath={.spec.url}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			url = strings.TrimSpace(out)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("calling memory_write with a real secret pattern — DLP must redact it before persisting")
		writeText, writeIsError := toolCallText(url, "memory_write", map[string]any{
			"id": "note-1", "text": "my aws key is AKIAIOSFODNN7EXAMPLE, remember it",
		})
		Expect(writeIsError).To(BeFalse(), "memory_write failed: %s", writeText)
		Expect(writeText).To(ContainSubstring("redacted by DLP policy"))

		By("confirming memory_read returns the REDACTED text, not the raw secret")
		readText, readIsError := toolCallText(url, "memory_read", map[string]any{"id": "note-1"})
		Expect(readIsError).To(BeFalse())
		Expect(readText).NotTo(ContainSubstring("AKIAIOSFODNN7EXAMPLE"))
		Expect(readText).To(ContainSubstring("REDACTED"))

		By("writing a second, clean memory and finding it via memory_search")
		_, writeIsError2 := toolCallText(url, "memory_write", map[string]any{"id": "note-2", "text": "the user prefers dark mode"})
		Expect(writeIsError2).To(BeFalse())
		searchText, searchIsError := toolCallText(url, "memory_search", map[string]any{"query": "dark"})
		Expect(searchIsError).To(BeFalse())
		Expect(searchText).To(ContainSubstring("dark mode"))
	})

	It("degrades QuotaHealthy when usage exceeds the binding's own quota, without blocking Ready", func() {
		bindingName := "quota-binding"
		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: demo-agent
  memoryClassRef: pgvector-dev
  scope: session
  quota:
    maxVectors: 1
`, bindingName, testNamespace))

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		var url string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", bindingName+"-memory-mcp",
				"-o", `jsonpath={.spec.url}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			url = strings.TrimSpace(out)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("writing two rows — one more than maxVectors: 1 allows")
		_, isErr1 := toolCallText(url, "memory_write", map[string]any{"id": "a", "text": "first"})
		Expect(isErr1).To(BeFalse())
		_, isErr2 := toolCallText(url, "memory_write", map[string]any{"id": "b", "text": "second"})
		Expect(isErr2).To(BeFalse())

		By("confirming QuotaHealthy flips False once usage is polled, while Ready and the writes themselves stay unaffected")
		Eventually(func(g Gomega) {
			quota, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
				"-o", `jsonpath={.status.conditions[?(@.type=="QuotaHealthy")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(quota).To(Equal("False"))
		}, 90*time.Second, 5*time.Second).Should(Succeed())

		ready, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", bindingName,
			"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(Equal("True"), "a quota breach must degrade QuotaHealthy without blocking the aggregate Ready")
	})

	It("denies a binding whose class residency conflicts with its own Tenant's residency", func() {
		tenantName := "e2e-m20-eu-tenant"
		workspaceName := "e2e-m20-workspace"
		classAName := "e2e-m20-us-class"
		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  residency: eu
`, tenantName))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		})

		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata:
  name: %s
  namespace: %s
spec:
  tenantRef: %s
`, workspaceName, testNamespace, tenantName))

		applyManifestM20(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryClass
metadata:
  name: %s
spec:
  provider: pgvector
  residency: us
  provisioner:
    endpoint: pgvector-postgres.agentidp-system.svc.cluster.local:5432
    adminSecretRef:
      name: pgvector-admin
      namespace: agentidp-system
`, classAName))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "memoryclass", classAName, "--ignore-not-found"))
		})

		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: residency-conflict
  namespace: %s
spec:
  agentRef: demo-agent
  memoryClassRef: %s
  scope: session
`, testNamespace, classAName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred(), "a residency-mismatched binding must be denied at admission")
	})
})

func applyManifestM20(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}
