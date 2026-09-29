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

// M29: the harness container is the author's. spec.harness.command, args and env reach the
// running process (harness-echo reports them at /debug/env for the names ECHO_DEBUG_ENV lists),
// env from a Secret and a ConfigMap included; changing any of them rolls the agent's sandbox and
// every session's; and admission refuses what a harness type would otherwise drop without a word.
// On kagent 0.10.x a Custom harness outside the sandbox is a kagent BYO Agent, whose deployment
// takes the entrypoint as one string: the command splits into cmd and args.
var _ = Describe("M29: harness command, args and env (reach the process, roll every sandbox on change, refused where they would be dropped)", Ordered, func() {
	const (
		testNamespace   = "e2e-m29"
		agentName       = "configured"
		sessionAgent    = "configured-sessions"
		curlPod         = "e2e-m29-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)

	// agentYAML renders a Custom harness-echo agent carrying every kind of author configuration.
	agentYAML := func(name, literal, scope string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  harness:
    type: Custom
    image: %[3]s
    command: ["/harness-echo"]
    args: ["--m29"]
    env:
    - {name: ECHO_DEBUG_ENV, value: "M29_LITERAL,M29_SECRET,M29_CONFIG"}
    - {name: M29_LITERAL, value: %[4]q}
    - name: M29_SECRET
      valueFrom: {secretKeyRef: {name: m29-secret, key: value}}
    - name: M29_CONFIG
      valueFrom: {configMapKeyRef: {name: m29-config, key: region}}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m29-key}
  sandbox: {enabled: true, scope: %[5]s, ttlSeconds: 600}
`, name, testNamespace, e2eImage("harness-echo"), literal, scope)
	}
	// debugEnv reads harness-echo's /debug/env from the sandbox behind url.
	debugEnv := func(g Gomega, url string) (args []string, env map[string]string) {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "10", url))
		g.Expect(err).NotTo(HaveOccurred())
		var got struct {
			Args []string          `json:"args"`
			Env  map[string]string `json:"env"`
		}
		g.Expect(json.Unmarshal([]byte(out), &got)).To(Succeed(), out)
		return got.Args, got.Env
	}
	claimUID := func(selector string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxclaims.extensions.agents.x-k8s.io", "-l", selector,
			"-o", "jsonpath={.items[0].metadata.uid}"))
		return strings.TrimSpace(out)
	}
	dryRun := func(manifest string) string {
		cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred(), "admitted: %s", out)
		return err.Error()
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m29-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: v1
kind: Secret
metadata: {name: m29-secret, namespace: %[1]s}
stringData: {value: from-a-secret}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: m29-config, namespace: %[1]s}
data: {region: eu-west}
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
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,sandboxclaims,sandboxtemplates,pods", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
		}
	})

	It("delivers command, args and env from a literal, a Secret and a ConfigMap to the running harness", func() {
		applyManifestM15(agentYAML(agentName, "first", "agent"))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="SandboxReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 4*time.Minute, 3*time.Second).Should(Succeed())

		url := fmt.Sprintf("http://%s-sandbox.%s.svc.cluster.local:8080/debug/env", agentName, testNamespace)
		Eventually(func(g Gomega) {
			args, env := debugEnv(g, url)
			g.Expect(args).To(Equal([]string{"/harness-echo", "--m29"}), "the command and args the spec set")
			g.Expect(env).To(HaveKeyWithValue("M29_LITERAL", "first"))
			g.Expect(env).To(HaveKeyWithValue("M29_SECRET", "from-a-secret"))
			g.Expect(env).To(HaveKeyWithValue("M29_CONFIG", "eu-west"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
	})

	It("rolls the agent's sandbox when its env changes", func() {
		before := claimUID("platform.agentidp.io/agent=" + agentName)
		Expect(before).NotTo(BeEmpty())
		applyManifestM15(agentYAML(agentName, "second", "agent"))
		url := fmt.Sprintf("http://%s-sandbox.%s.svc.cluster.local:8080/debug/env", agentName, testNamespace)
		Eventually(func(g Gomega) {
			g.Expect(claimUID("platform.agentidp.io/agent="+agentName)).NotTo(BeElementOf(before, ""), "the claim is recreated")
			_, env := debugEnv(g, url)
			g.Expect(env).To(HaveKeyWithValue("M29_LITERAL", "second"))
		}, 4*time.Minute, 3*time.Second).Should(Succeed())
	})

	It("rolls a session's sandbox too", func() {
		applyManifestM15(agentYAML(sessionAgent, "first", "session"))
		agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, sessionAgent)
		send := func(g Gomega) {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","contextId":"m29-ctx","parts":[{"kind":"text","text":"hi"}]}}}`,
				time.Now().UnixNano())
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "60",
				"-X", "POST", agentURL, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo"), out)
		}
		Eventually(send, 4*time.Minute, 5*time.Second).Should(Succeed())
		selector := "platform.agentidp.io/agent=" + sessionAgent
		before := claimUID(selector)
		Expect(before).NotTo(BeEmpty(), "the session has a claim of its own")

		applyManifestM15(agentYAML(sessionAgent, "second", "session"))
		Eventually(func(g Gomega) {
			g.Expect(claimUID(selector)).NotTo(BeElementOf(before, ""), "the session's claim is recreated from the new template")
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
		Eventually(send, 4*time.Minute, 5*time.Second).Should(Succeed(), "the conversation continues on the new sandbox")
	})

	It("refuses harness fields a type would drop, and names the platform sets", func() {
		base := func(harness string) string {
			return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: refused, namespace: %s}
spec:
  harness: %s
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m29-key}
`, testNamespace, harness)
		}
		Expect(dryRun(base(`{type: Declarative, image: "ghcr.io/example/mine:1"}`))).To(ContainSubstring("do not apply to a Declarative harness"))
		Expect(dryRun(base(`{type: LangGraph, image: "ghcr.io/example/mine:1"}`))).To(ContainSubstring("use type Custom to run your own image"))
		Expect(dryRun(base(`{type: Custom, image: "ghcr.io/example/mine:1", env: [{name: AGENTIDP_MODEL_NAME, value: x}]}`))).
			To(ContainSubstring("may not set a name the platform sets itself"))
		Expect(dryRun(base(`{type: Custom, image: "ghcr.io/example/mine:1", env: [{name: NODE, valueFrom: {fieldRef: {fieldPath: spec.nodeName}}}]}`))).
			To(ContainSubstring("fieldRef"), "a harness reads no pod field: the env type has no fieldRef at all")
		if !kagentIsV1alpha2() {
			// Out of agent-sandbox on kagent 1.0 is a kagent byo Harness, which runs images by digest (M33).
			Expect(dryRun(base(`{type: Custom, image: "ghcr.io/example/mine:1"}`) + "  sandbox: {enabled: false}\n")).
				To(ContainSubstring("a kagent byo Harness runs a digest-pinned image"))
		}
	})

	It("on kagent 0.10.x, splits the command into the BYO deployment's cmd and args", func() {
		if !kagentIsV1alpha2() {
			Skip("kagent 1.0 runs Custom harnesses in agent-sandbox only")
		}
		const byoAgent = "configured-byo"
		manifest := strings.Replace(agentYAML(byoAgent, "byo", "agent"), "sandbox: {enabled: true, scope: agent, ttlSeconds: 600}", "sandbox: {enabled: false}", 1)
		applyManifestM15(manifest)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agents.kagent.dev", byoAgent,
				"-o", `jsonpath={.spec.byo.deployment.cmd}|{.spec.byo.deployment.args}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(`/harness-echo|["--m29"]`))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			args, env := debugEnv(g, fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/debug/env", byoAgent, testNamespace))
			g.Expect(args).To(Equal([]string{"/harness-echo", "--m29"}))
			g.Expect(env).To(HaveKeyWithValue("M29_SECRET", "from-a-secret"))
		}, 4*time.Minute, 3*time.Second).Should(Succeed())
	})
})
