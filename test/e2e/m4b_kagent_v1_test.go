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

// M4b: the kagent 1.0 (kagent.dev/v1alpha3) lane — hack/kind/bootstrap.sh with
// KAGENT_API_VERSION=v1alpha3 on its own kind cluster: Substrate + kagent 1.0.0-alpha2, the
// operator on its v1alpha3 path. What M4 proves for kagent 0.10.x this proves for kagent 1.0:
//
//   - a Declarative ManagedAgent renders one AgentTemplate + one Harness (no Agent), the
//     ModelConfig at v1alpha3, and HarnessReady follows the template's status entry for it;
//   - a Custom harness is refused honestly (KagentBYOContractIncompatible);
//   - through OUR gateway, a message/send is answered by the mockllm echo: the ext-proc mints
//     the session, the operator creates one kagent AgentInstance per session, and the session
//     router bridges JSON-RPC to A2A gRPC against it;
//   - a second contextId gets a second instance; deleting a session deletes its instance.
//
// Skipped unless the cluster serves agenttemplates.kagent.dev.
var _ = Describe("M4b: kagent v1alpha3 (AgentTemplate + Harness rendered; instance per session; message/send bridged to A2A gRPC through the gateway)", Ordered, func() {
	const (
		testNamespace   = "e2e-m4b"
		agentName       = "coding-helper"
		curlPod         = "e2e-m4b-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)

	send := func(contextID, text string) (int, string) {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
		script := fmt.Sprintf(`curl -sS -m 90 -o /tmp/out -w '%%{http_code}' -X POST %s -H "Content-Type: application/json" -d '%s'; echo; cat /tmp/out`, agentURL, body)
		var status int
		var out string
		Eventually(func(g Gomega) {
			result, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.SplitN(strings.TrimSpace(result), "\n", 2)
			g.Expect(lines).To(HaveLen(2), "want a status line and a body, got %q", result)
			_, err = fmt.Sscanf(lines[0], "%d", &status)
			g.Expect(err).NotTo(HaveOccurred())
			out = lines[1]
		}, 60*time.Second, 3*time.Second).Should(Succeed())
		return status, out
	}
	sessionFor := func(contextID string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-l", "platform.agentidp.io/agent="+agentName,
			"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.contextId=="%s")]}{.metadata.name}{end}`, contextID)))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "agenttemplates.kagent.dev")); err != nil {
			Skip("kagent v1alpha3 lane not present (bootstrap with KAGENT_API_VERSION=v1alpha3): " + err.Error())
		}
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "run", curlPod, "--image=curlimages/curl:latest",
			"--restart=Never", "--command", "--", "sleep", "3600"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agenttemplates,harnesses,modelconfigs,agentsessions", "-o", "yaml"))
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=60"))
			ctrl, _ := utils.Run(exec.Command("kubectl", "-n", "kagent", "logs", "deploy/kagent-controller", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nrouter:\n%s\nkagent controller:\n%s\n", out, router, ctrl)
		}
	})

	It("renders an AgentTemplate + Harness and the template becomes Ready under kagent", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are a helpful coding assistant."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, agentName, testNamespace))

		for _, kind := range []string{"agenttemplates.kagent.dev/" + agentName, "harnesses.kagent.dev/" + agentName + "-harness", "modelconfigs.kagent.dev/" + agentName + "-model"} {
			Eventually(func(g Gomega) {
				_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind))
				g.Expect(err).NotTo(HaveOccurred())
			}, 60*time.Second, 2*time.Second).Should(Succeed(), kind)
		}
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agents.kagent.dev", "--ignore-not-found"))
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "no v1alpha2 Agent on the v1alpha3 path")
		version, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelconfigs.kagent.dev/"+agentName+"-model", "-o", "jsonpath={.apiVersion}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(version).To(Equal("kagent.dev/v1alpha3"))

		By("kagent compiles the pair into a revision and snapshots it — this takes a minute or two")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}|{.status.conditions[?(@.type=="HarnessReady")].reason}|{.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True|AgentTemplateReady|True"))
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
		revision, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agenttemplates.kagent.dev/"+agentName, "-o",
			"jsonpath={.status.harnesses[0].latestSuccessfulRevision}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(revision).NotTo(BeEmpty())
		endpoint, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.status.endpoint}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint).To(Equal(agentURL), "the gateway URL, as for every other agent")
	})

	It("refuses a Custom harness honestly on kagent v1", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: byo-on-v1
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-echo:dev
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, testNamespace))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "byo-on-v1", "-o",
				`jsonpath={.status.conditions[?(@.type=="HarnessReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("KagentBYOContractIncompatible"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "byo-on-v1", "--wait=false"))
	})

	It("answers message/send through the gateway via an AgentInstance per session, bridged to A2A gRPC", func() {
		var body string
		Eventually(func(g Gomega) {
			status, out := send("ctx-a", "e2e-m4b-probe")
			g.Expect(status).To(Equal(200), "body: %s", out)
			g.Expect(out).To(ContainSubstring("mockllm-echo"), "body: %s", out)
			body = out
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		Expect(body).To(ContainSubstring(`"contextId":"ctx-a"`), "the client's contextId is preserved")

		sessionA := sessionFor("ctx-a")
		Expect(sessionA).NotTo(BeEmpty())
		instA, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionA, "-o", "jsonpath={.status.kagentInstanceID}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(instA).NotTo(BeEmpty())

		Eventually(func(g Gomega) {
			status, out := send("ctx-b", "second conversation")
			g.Expect(status).To(Equal(200), "body: %s", out)
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		sessionB := sessionFor("ctx-b")
		instB, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionB, "-o", "jsonpath={.status.kagentInstanceID}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(instB).NotTo(BeEmpty())
		Expect(instB).NotTo(Equal(instA), "one AgentInstance per conversation")

		By("deleting session A deletes its instance and the router answers 410 afterwards")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "agentsession", sessionA, "--subresource=status",
			"--type=merge", "-p", fmt.Sprintf(`{"status":{"endedAt":"%s"}}`, time.Now().UTC().Format(time.RFC3339))))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			status, _ := send("ctx-a", "after the end")
			g.Expect(status).To(Equal(410))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
	})
})
