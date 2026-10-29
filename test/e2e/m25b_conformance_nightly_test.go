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
	"context"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/pkg/harness/conformance"
	"github.com/intutic/agent-idp/test/utils"
)

// M25b is M25's nightly half: the catalog's nightly tier (hack/harness-catalog.yaml: the coding
// agents and agent servers, Claude Code, Aider, OpenHands, SWE-agent, Goose, Codex, Qwen Code,
// TrueForge and those added since) hold the Agent Runtime Contract through the live gateway. They
// sit in their own lane because each image is hundreds of megabytes to minutes to build
// (`HARNESS_IMAGES="$(hack/gen-harness-catalog.py images --tier nightly)" make harness-images`,
// then kind load) and a turn is a whole agent run, not one model call — Claude Code's goes to
// LiteLLM's Anthropic-format /v1/messages through the same guardian. The "[nightly]" in the
// container's text is what keeps every spec here, and therefore this BeforeAll, out of e2e-fast.
var _ = Describe("M25b: conformance [nightly] (the coding-agent catalog harnesses hold the Agent Runtime Contract through the live gateway)", Ordered, func() {
	const (
		testNamespace   = "e2e-m25b"
		apiKeySecret    = "conformance-key"
		policyName      = "conformance-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	var agents []struct{ name, harnessType string }
	for _, c := range harnessCatalog("nightly") {
		agents = append(agents, struct{ name, harnessType string }{"catalog-" + c.Class, c.Type})
	}
	var (
		portForward *exec.Cmd
		localBase   string
	)

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		// The same policy M25 uses: every coding agent's model calls — Claude Code's Anthropic-format
		// ones included — go through the guardian sidecar, exactly as they would in production.
		var manifest strings.Builder
		fmt.Fprintf(&manifest, `
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
`, policyName, testNamespace)
		for _, a := range agents {
			// No image: the type's HarnessClass supplies the image and the webhook sandboxes it.
			fmt.Fprintf(&manifest, `---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: %s
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    policyRef: %s
`, a.name, testNamespace, a.harnessType, apiKeySecret, policyName)
		}
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest.String())
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		for _, a := range agents {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", a.name, "-o",
					`jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}{.status.conditions[?(@.type=="SandboxReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("TrueTrueTrue"), a.name)
			}, 480*time.Second, 5*time.Second).Should(Succeed())
		}

		By("port-forwarding the gateway, so the checker runs exactly as cmd/agent-conformance would")
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		port := l.Addr().(*net.TCPAddr).Port
		Expect(l.Close()).To(Succeed())
		portForward = exec.Command("kubectl", "-n", "agentidp-system", "port-forward", "svc/agentidp-gateway", fmt.Sprintf("%d:80", port))
		portForward.Stdout, portForward.Stderr = GinkgoWriter, GinkgoWriter
		Expect(portForward.Start()).To(Succeed())
		localBase = fmt.Sprintf("http://127.0.0.1:%d", port)
		Eventually(func() error {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
			if err == nil {
				_ = c.Close()
			}
			return err
		}, 30*time.Second, time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if portForward != nil && portForward.Process != nil {
			_ = portForward.Process.Kill()
			_ = portForward.Wait()
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	for _, a := range agents {
		It("holds the contract for the "+a.name+" harness", func() {
			path := fmt.Sprintf("/a2a/%s/%s/", testNamespace, a.name)
			var rep conformance.Report
			// A coding agent's turn is a whole run (several model calls, tool use, a commit), so
			// each probe gets minutes, and the whole check retries across the gateway's xDS push.
			// The slowest is OpenClaw, which starts a gateway for each conversation: ten to forty
			// seconds under gVisor before the turn's own half minute, about a minute for each of the
			// checker's dozen conversations, and longer beside the other sandboxes. An 8-minute
			// check never finished it there (2026-10-29).
			Eventually(func(g Gomega) {
				ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
				defer cancel()
				rep = conformance.Run(ctx, &http.Client{Timeout: 4 * time.Minute}, localBase+path,
					conformance.Options{ExpectedURL: gatewayEndpoint + path, Token: gatewayToken()})
				g.Expect(rep.Conformant()).To(BeTrue(), rep.String())
			}, 20*time.Minute, 15*time.Second).Should(Succeed())
			_, _ = fmt.Fprint(GinkgoWriter, rep.String())
			for _, r := range rep.Results {
				if !r.Passed {
					_, _ = fmt.Fprintf(GinkgoWriter, "SHOULD not met by %s: %s %s (%s)\n", a.name, r.ID, r.Title, r.Detail)
				}
			}
		})
	}
})
