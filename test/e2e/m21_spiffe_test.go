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
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M21's milestone-closing scenario: a credentialSource=spiffe ToolBinding fronts memory-mcp's
// SPIFFE mTLS listener with an agentgateway route whose backend leg presents the gateway's
// own X.509-SVID. What this proves, and what it doesn't:
//   - proves: the gateway->tool leg is mutually authenticated with SPIRE-issued, rotating
//     SVIDs; the tool refuses callers without the gateway's identity; the binding creates no
//     Secret; SVID rotation needs no restart on either side; the secret path still works.
//   - does not claim: per-agent identity. The gateway holds one SVID, and the caller->gateway
//     leg is plaintext (kagent's RemoteMCPServer can't present client certificates) — see
//     ToolBindingReconciler.reconcileSpiffeCredential's doc.
//
// Calls originate from a probe pod in the "kagent" namespace (the real RemoteMCPServer caller),
// for the same reason as M20's gate: an LLM tool-calling loop would only re-prove kagent's
// own RemoteMCPServer plumbing, which M13 already covers.
//
// Assumes hack/kind/bootstrap.sh stood up the dev cluster with spiffe.enabled and
// spiffe.svidTTL=2m (charts/agent-idp/dev-values.yaml).
var _ = Describe("M21: SPIFFE (spiffe-sourced ToolBinding -> SVID-authenticated MCP call with zero Secrets; rotation transparent; secret-path agents unaffected)", Ordered, func() {
	const (
		testNamespace = "e2e-m21"
		callerProbe   = "e2e-m21-caller" // kagent namespace: reaches the gateway
		noSVIDProbe   = "e2e-m21-nosvid" // agentidp-system: reaches memory-mcp:8443 directly, holds no SVID
		memoryBinding = "notes"
		spiffeBinding = "memory-spiffe"
		mtlsURL       = "https://memory-mcp.agentidp-system.svc.cluster.local:8443/mcp/" + testNamespace + "/" + memoryBinding
		memoryMCPID   = "spiffe://agentidp.dev/ns/agentidp-system/sa/memory-mcp"
	)

	startProbe := func(ns, name string) {
		applyManifestM21(fmt.Sprintf(`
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
    command: ["sleep", "900"]
`, name, ns))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pod", name, "-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Running"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		startProbe(kagentCallerNamespace(), callerProbe)
		startProbe("agentidp-system", noSVIDProbe)

		By("provisioning a MemoryBinding for the tool to serve")
		applyManifestM21(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: demo-agent
  memoryClassRef: pgvector-dev
  scope: session
`, memoryBinding, testNamespace))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "memorybinding", memoryBinding,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", kagentCallerNamespace(), "delete", "pod", callerProbe, "--ignore-not-found", "--force", "--grace-period=0"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "delete", "pod", noSVIDProbe, "--ignore-not-found", "--force", "--grace-period=0"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"toolbindings,remotemcpservers,agentgatewaypolicies,agentgatewaybackends,httproutes,secrets", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M21 objects:\n%s\n", out)
			logs, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/memory-mcp", "--tail=30"))
			_, _ = fmt.Fprintf(GinkgoWriter, "memory-mcp logs:\n%s\n", logs)
		}
	})

	// toolCall POSTs an MCP tools/call from the kagent-namespace probe and returns the first
	// content text and isError.
	toolCall := func(url, tool string, args map[string]any) (string, bool, error) {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}})
		Expect(err).NotTo(HaveOccurred())
		curlArgs := []string{"-n", kagentCallerNamespace(), "exec", callerProbe, "--",
			"curl", "-sS", "-m", "15", "-X", "POST", url, "-H", "Content-Type: application/json", "-d", string(body)}
		if strings.HasPrefix(url, "http://memory-mcp.") {
			// memory-mcp's plaintext listener wants the binding's own token; the gateway's
			// SPIFFE route is authorized by the gateway's SVID instead.
			curlArgs = append(curlArgs, "-H", "Authorization: Bearer "+memoryBearer(url))
		}
		out, err := utils.Run(exec.Command("kubectl", curlArgs...))
		if err != nil {
			return "", false, err
		}
		var resp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil || len(resp.Result.Content) == 0 {
			return "", false, fmt.Errorf("unexpected MCP response %q: %v", out, err)
		}
		return resp.Result.Content[0].Text, resp.Result.IsError, nil
	}

	// servedCertStart reads the notBefore of the SVID memory-mcp currently serves on :8443, from
	// a client holding no certificate: the server's certificate is visible before the handshake
	// fails on the missing client certificate.
	startDate := regexp.MustCompile(`start date: (.+)`)
	servedCertStart := func() string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", noSVIDProbe, "--",
			"curl", "-skv", "-m", "10", "-X", "POST", mtlsURL, "-d", "{}"))
		m := startDate.FindStringSubmatch(out)
		if m == nil {
			return ""
		}
		return strings.TrimSpace(m[1])
	}

	var gatewayURL string

	It("routes a spiffe ToolBinding through the gateway with an SVID-authenticated backend leg and no Secret", func() {
		applyManifestM21(fmt.Sprintf(`
apiVersion: kagent.dev/%[5]s
kind: RemoteMCPServer
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  description: memory tool reached over SPIFFE mTLS
  url: http://unrouted.invalid/
---
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  agentRef: demo-agent
  toolRef: {kind: RemoteMCPServer, name: %[1]s}
  credentialSource: spiffe
  spiffe:
    url: %[3]s
    serverID: %[4]s
`, spiffeBinding, testNamespace, mtlsURL, memoryMCPID, kagentAPIVersion()))

		By("waiting for CredentialReady=True/SpiffeRouted (route accepted AND SPIFFE TLS policy attached)")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", spiffeBinding,
				"-o", `jsonpath={.status.conditions[?(@.type=="CredentialReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("SpiffeRouted"))
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		By("confirming the RemoteMCPServer now points at the binding's gateway endpoint")
		endpoint, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", spiffeBinding, "-o", `jsonpath={.status.endpoint}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint).To(Equal("http://agentidp-gateway.agentidp-system.svc.cluster.local/tools/" + testNamespace + "/" + spiffeBinding))
		Eventually(func(g Gomega) {
			url, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", spiffeBinding, "-o", `jsonpath={.spec.url}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(url).To(Equal(endpoint))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		gatewayURL = endpoint

		By("confirming the binding owns no Secret and reports none")
		credSecret, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", spiffeBinding, "-o", `jsonpath={.status.credentialSecret}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(credSecret).To(BeEmpty())
		owners, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secrets",
			"-o", `jsonpath={range .items[*]}{.metadata.name}={.metadata.ownerReferences[*].kind}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(owners).NotTo(ContainSubstring("ToolBinding"), "a spiffe ToolBinding must not own any Secret")

		By("writing and reading memory through the gateway — only succeeds if memory-mcp accepted the gateway's SVID")
		text, isErr, err := toolCall(gatewayURL, "memory_write", map[string]any{"id": "s1", "text": "delivered over SPIFFE mTLS"})
		Expect(err).NotTo(HaveOccurred())
		Expect(isErr).To(BeFalse(), text)
		text, isErr, err = toolCall(gatewayURL, "memory_read", map[string]any{"id": "s1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(isErr).To(BeFalse(), text)
		Expect(text).To(ContainSubstring("delivered over SPIFFE mTLS"))

		By("confirming memory-mcp's mTLS listener refuses a same-namespace caller that holds no SVID")
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", noSVIDProbe, "--",
			"curl", "-sSk", "-m", "10", "-X", "POST", mtlsURL, "-H", "Content-Type: application/json",
			"-d", `{"jsonrpc":"2.0","id":"1","method":"tools/call","params":{"name":"memory_read","arguments":{"id":"s1"}}}`))
		Expect(err).To(HaveOccurred(), "a certificate-less call to the mTLS listener must fail, got: %s", out)
		Expect(out).NotTo(ContainSubstring("delivered over SPIFFE mTLS"))
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/memory-mcp", "--since=2m"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("client didn't provide a certificate"))
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})

	It("keeps serving through SVID rotation on both sides with no restart", func() {
		Expect(gatewayURL).NotTo(BeEmpty(), "depends on the previous spec")
		start := time.Now()
		firstCert := servedCertStart()
		Expect(firstCert).NotTo(BeEmpty(), "could not read memory-mcp's served certificate")
		restartsBefore, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "pods", "-l", "app=memory-mcp",
			"-o", `jsonpath={.items[0].status.containerStatuses[0].restartCount}`))
		Expect(err).NotTo(HaveOccurred())

		By("waiting for memory-mcp to serve a new SVID (2m TTL, rotated at half-life)")
		Eventually(func(g Gomega) {
			g.Expect(servedCertStart()).NotTo(Equal(firstCert))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())

		By("waiting past one full SVID lifetime, so every SVID either side held at the start has expired")
		if remaining := 135*time.Second - time.Since(start); remaining > 0 {
			time.Sleep(remaining)
		}

		text, isErr, err := toolCall(gatewayURL, "memory_read", map[string]any{"id": "s1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(isErr).To(BeFalse(), text)
		Expect(text).To(ContainSubstring("delivered over SPIFFE mTLS"))

		restartsAfter, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "pods", "-l", "app=memory-mcp",
			"-o", `jsonpath={.items[0].status.containerStatuses[0].restartCount}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(restartsAfter).To(Equal(restartsBefore), "rotation must not require a restart")
	})

	It("leaves the secret path working, including on a RemoteMCPServer another controller created", func() {
		memoryTool := memoryBinding + "-memory-mcp" // created by MemoryBindingReconciler
		plainURL, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", memoryTool, "-o", `jsonpath={.spec.url}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(plainURL).To(HavePrefix("http://memory-mcp."))

		applyManifestM21(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata:
  name: memory-token
  namespace: %[1]s
stringData:
  api-key: not-checked-by-memory-mcp
---
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: memory-secret
  namespace: %[1]s
spec:
  agentRef: demo-agent
  toolRef: {kind: RemoteMCPServer, name: %[2]s}
  credentialSource: secret
  secretRef: memory-token
`, testNamespace, memoryTool))

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", "memory-secret",
				"-o", `jsonpath={.status.conditions[?(@.type=="CredentialReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("SecretProjected"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the headersFrom patch left the creator's url and description in place")
		spec, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpserver", memoryTool,
			"-o", `jsonpath={.spec.url}|{.spec.description}|{.spec.headersFrom[0].valueFrom.name}`))
		Expect(err).NotTo(HaveOccurred())
		parts := strings.Split(spec, "|")
		Expect(parts).To(HaveLen(3))
		Expect(parts[0]).To(Equal(plainURL))
		Expect(parts[1]).NotTo(BeEmpty())
		Expect(parts[2]).To(Equal("tb-memory-secret-cred-header"), "the Bearer header Secret derived from the binding's credential")

		By("calling the tool on its plaintext path, unaffected by SPIFFE being enabled")
		text, isErr, err := toolCall(plainURL, "memory_read", map[string]any{"id": "s1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(isErr).To(BeFalse(), text)
		Expect(text).To(ContainSubstring("delivered over SPIFFE mTLS"))
	})
})

func applyManifestM21(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}
