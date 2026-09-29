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

// M30: harness types are HarnessClasses. The chart installs one per built-in framework; an
// installation adds its own with kubectl, and a ManagedAgent names it as its harness.type
// (case-insensitively). The class's image and defaults reach the agent's sandbox, the agent's
// own env overrides a default, a changed class rolls its agents, and a missing class is reported
// as HarnessClassNotFound until it comes back.
var _ = Describe("M30: harness classes (built-ins installed; a class added with kubectl runs agents; class changes roll them; a missing class is reported)", Ordered, func() {
	const (
		testNamespace   = "e2e-m30"
		className       = "m30-echo"
		agentName       = "classy"
		curlPod         = "e2e-m30-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	classYAML := func(defaultLevel string) string {
		repo, tag, _ := strings.Cut(e2eImage("harness-echo"), ":")
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata: {name: %s}
spec:
  description: harness-echo, offered as a class of its own (M30).
  image: {repository: %s, tag: %q}
  capabilities: {toolProtocols: [utcp]}
  defaults:
    env:
    - {name: ECHO_DEBUG_ENV, value: "M30_LEVEL,M30_OWN"}
    - {name: M30_LEVEL, value: %q}
`, className, repo, tag, defaultLevel)
	}
	// On kagent 1.0 the agent runs in agent-sandbox, whose facet reports the class; on kagent
	// 0.10.x, with sandbox.enabled unset, it is a kagent BYO Agent, and the harness facet does.
	harnessHost, harnessCondition := agentName+"-sandbox", "SandboxReady"
	if kagentIsV1alpha2() {
		harnessHost, harnessCondition = agentName, "HarnessReady"
	}
	debugEnv := func(g Gomega) map[string]string {
		url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/debug/env", harnessHost, testNamespace)
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "10", url))
		g.Expect(err).NotTo(HaveOccurred())
		var got struct {
			Env map[string]string `json:"env"`
		}
		g.Expect(json.Unmarshal([]byte(out), &got)).To(Succeed(), out)
		return got.Env
	}
	condition := func(typ string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
			"-o", fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%s")].status}/{.status.conditions[?(@.type=="%s")].reason}`, typ, typ)))
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "harnessclass", className, "--ignore-not-found"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m30-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
`, testNamespace))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "run", curlPod, "--image=curlimages/curl:8.11.1",
			"--restart=Never", "--command", "--", "sleep", "3600"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "harnessclass", className, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,sandboxclaims,sandboxtemplates,pods", "-o", "wide"))
			classes, _ := utils.Run(exec.Command("kubectl", "get", "harnessclasses", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nclasses:\n%s\n", out, classes)
		}
	})

	It("installs a HarnessClass for every built-in harness type", func() {
		out, err := utils.Run(exec.Command("kubectl", "get", "harnessclasses", "-o", "jsonpath={.items[*].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		for _, name := range []string{"langgraph", "crewai", "autogen", "googleadk", "msagentframework", "claudecode", "openhands", "sweagent", "goose", "aider"} {
			Expect(strings.Fields(out)).To(ContainElement(name))
		}
	})

	It("runs an agent on a class added with kubectl, from its image and defaults, the agent's env winning", func() {
		applyManifestM15(classYAML("from-the-class"))
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  harness:
    type: M30-Echo
    env: [{name: M30_OWN, value: from-the-agent}]
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m30-key}
`, agentName, testNamespace))
		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "30",
				"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json",
				"-d", `{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m1","parts":[{"kind":"text","text":"hi"}]}}}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo"), out)
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			env := debugEnv(g)
			g.Expect(env).To(HaveKeyWithValue("M30_LEVEL", "from-the-class"))
			g.Expect(env).To(HaveKeyWithValue("M30_OWN", "from-the-agent"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
	})

	It("rolls the agent's sandbox when its class changes", func() {
		applyManifestM15(classYAML("changed-in-the-class"))
		Eventually(func(g Gomega) {
			g.Expect(debugEnv(g)).To(HaveKeyWithValue("M30_LEVEL", "changed-in-the-class"))
		}, 4*time.Minute, 3*time.Second).Should(Succeed())
	})

	It("reports HarnessClassNotFound while the class is gone, and recovers when it returns", func() {
		_, err := utils.Run(exec.Command("kubectl", "delete", "harnessclass", className))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string { return condition(harnessCondition) }, 2*time.Minute, 3*time.Second).
			Should(Equal("False/HarnessClassNotFound"))

		applyManifestM15(classYAML("from-the-class"))
		Eventually(func() string { return condition(harnessCondition) }, 4*time.Minute, 3*time.Second).
			Should(HavePrefix("True/"), "the class watch requeues the agent without waiting for the resync")
	})
})
