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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/pkg/harness/conformance"
	"github.com/intutic/agent-idp/test/utils"
)

// M25's gate: the Agent Runtime Contract (docs/spec/agent-runtime-contract.md) holds for all
// three harness shapes the platform runs — kagent-routed (Declarative), the Go reference
// harness (sandboxed), and the Python multi-turn reference harness (sandboxed) — checked through the
// live gateway by the same pkg/harness/conformance code `cmd/agent-conformance` runs, and the
// spec's own example documents are accepted by every one of them.
var _ = Describe("M25: conformance (Agent Runtime Contract holds for every harness shape through the live gateway; spec examples validated live)", Ordered, func() {
	const (
		testNamespace   = "e2e-m25"
		apiKeySecret    = "conformance-key"
		policyName      = "conformance-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	agents := []struct{ name, harness string }{
		{"kagent-routed", "  harness:\n    type: Declarative\n    systemMessage: \"Answer briefly.\"\n"},
		{"reference-go", "  harness:\n    type: Custom\n    image: ghcr.io/intutic/harness-echo:dev\n  sandbox:\n    enabled: true\n"},
		{"multiturn-python", "  harness:\n    type: Custom\n    image: ghcr.io/intutic/harness-chat:dev\n  sandbox:\n    enabled: true\n"},
		// The catalog harnesses (Slice C): a type, no image — its HarnessClass supplies the image
		// and the webhook sandboxes it. Each image passed cmd/agent-conformance against mockllm
		// locally before it joined this matrix; here the same check runs through the live gateway.
		{"catalog-langgraph", "  harness:\n    type: LangGraph\n"},
		{"catalog-crewai", "  harness:\n    type: CrewAI\n"},
		{"catalog-autogen", "  harness:\n    type: AutoGen\n"},
		{"catalog-googleadk", "  harness:\n    type: GoogleADK\n"},
		{"catalog-msagentframework", "  harness:\n    type: MSAgentFramework\n"},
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
			fmt.Fprintf(&manifest, `---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
%s  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    policyRef: %s
`, a.name, testNamespace, a.harness, apiKeySecret, policyName)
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
			}, 240*time.Second, 5*time.Second).Should(Succeed())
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
			// The first calls after readiness can race the gateway's xDS push and the
			// AgentCard's first projection with an endpoint; conformance must hold once settled.
			Eventually(func(g Gomega) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				rep = conformance.Run(ctx, &http.Client{Timeout: 90 * time.Second}, localBase+path,
					conformance.Options{ExpectedURL: gatewayEndpoint + path, Token: gatewayToken()})
				g.Expect(rep.Conformant()).To(BeTrue(), rep.String())
			}, 4*time.Minute, 10*time.Second).Should(Succeed())
			_, _ = fmt.Fprint(GinkgoWriter, rep.String())
			for _, r := range rep.Results {
				if !r.Passed {
					_, _ = fmt.Fprintf(GinkgoWriter, "SHOULD not met by %s: %s %s (%s)\n", a.name, r.ID, r.Title, r.Detail)
				}
			}
		})
	}

	It("accepts the spec's example documents on every harness", func() {
		// utils.Run changes the working directory to the project root, so resolve from there.
		root, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		examples := filepath.Join(root, "docs", "spec", "examples")
		request, err := os.ReadFile(filepath.Join(examples, "message-send-request.json"))
		Expect(err).NotTo(HaveOccurred())
		var exampleResponse, exampleCard map[string]any
		for file, into := range map[string]*map[string]any{"message-send-response.json": &exampleResponse, "agent-card.json": &exampleCard} {
			raw, err := os.ReadFile(filepath.Join(examples, file))
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Unmarshal(raw, into)).To(Succeed(), file)
		}

		for _, a := range agents {
			base := fmt.Sprintf("%s/a2a/%s/%s/", localBase, testNamespace, a.name)

			req, err := http.NewRequest(http.MethodPost, base, bytes.NewReader(request))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+gatewayToken())
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			Expect(err).NotTo(HaveOccurred())
			var live map[string]any
			Expect(json.Unmarshal(body, &live)).To(Succeed(), "%s: %s", a.name, body)
			Expect(live["jsonrpc"]).To(Equal(exampleResponse["jsonrpc"]), a.name)
			Expect(live["id"]).To(Equal(exampleResponse["id"]), a.name)
			Expect(live).To(HaveKey("result"), "%s: %s", a.name, body)

			resp, err = http.Get(base + ".well-known/agent-card.json")
			Expect(err).NotTo(HaveOccurred())
			var card map[string]any
			Expect(json.NewDecoder(resp.Body).Decode(&card)).To(Succeed())
			_ = resp.Body.Close()
			for key := range exampleCard {
				Expect(card).To(HaveKey(key), "%s's live card lacks the example card's %q", a.name, key)
			}
		}
	})
})
