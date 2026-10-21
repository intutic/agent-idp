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

// M4b: the kagent 1.0 (api.kagent.dev/v1alpha3) lane — hack/kind/bootstrap.sh with
// KAGENT_API_VERSION=v1alpha3 on its own kind cluster: Substrate + kagent 1.0.0-alpha4, the
// operator on its v1alpha3 path. What M4 proves for kagent 0.10.x this proves for kagent 1.0:
//
//   - a Declarative ManagedAgent renders one AgentTemplate + one Harness (no Agent), the
//     ModelConfig at v1alpha3, and HarnessReady follows the template's status entry for it;
//   - a Custom harness is defaulted into agent-sandbox (kagent 1.0 serves Declarative only) and becomes Ready;
//   - through OUR gateway, a message/send is answered by the mockllm echo: the ext-proc mints
//     the session, the operator creates one kagent Session per session, and the session
//     router bridges JSON-RPC to A2A gRPC against it;
//   - a second contextId gets a second instance; deleting a session deletes its instance;
//   - message/stream is bridged from the instance's A2A gRPC stream to A2A v0.3 server-sent events;
//   - the Agent Runtime Contract (ARC-1..8) holds through the gateway for a kagent-1.0 agent,
//     checked by the same pkg/harness/conformance code M25 runs for the other three shapes.
//
// Skipped unless the cluster serves agenttemplates.api.kagent.dev.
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
		script := fmt.Sprintf(`curl -sS -m 90 -o /tmp/out -w '%%{http_code}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'; echo; cat /tmp/out`, agentURL, body)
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
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "agenttemplates.api.kagent.dev")); err != nil {
			Skip("kagent v1alpha3 lane not present (bootstrap with KAGENT_API_VERSION=v1alpha3): " + err.Error())
		}
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		// kagent resolves a Harness's WorkerPool in the AgentTemplate's OWN namespace, so every
		// namespace that hosts kagent-1.0 agents needs its own Substrate WorkerPool and a
		// credential-policy entry. The Workspace reconciler provisions both (S2); this is the
		// onboarding step a tenant admin performs, not a test-only shortcut.
		onboardNamespaceForKagent(testNamespace, "")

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

		for _, kind := range []string{"agents.api.kagent.dev/" + agentName, "agenttemplates.api.kagent.dev/" + agentName, "harnesses.api.kagent.dev/" + agentName + "-harness", "modelconfigs.api.kagent.dev/" + agentName + "-model"} {
			Eventually(func(g Gomega) {
				_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind))
				g.Expect(err).NotTo(HaveOccurred())
			}, 60*time.Second, 2*time.Second).Should(Succeed(), kind)
		}
		// kagent 1.0 does not serve agents.kagent.dev at all, so kubectl errors on the kind
		// itself; the assertion only bites where the old CRD is somehow still installed.
		if out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agents.kagent.dev", "--ignore-not-found")); err == nil {
			Expect(strings.TrimSpace(out)).To(BeEmpty(), "no v1alpha2 Agent on the v1alpha3 path")
		}
		version, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelconfigs.api.kagent.dev/"+agentName+"-model", "-o", "jsonpath={.apiVersion}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(version).To(Equal("api.kagent.dev/v1alpha3"))

		By("kagent compiles the pair into a revision and snapshots it — this takes a minute or two")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}|{.status.conditions[?(@.type=="HarnessReady")].reason}|{.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True|AgentReady|True"))
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
		revision, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agents.api.kagent.dev/"+agentName, "-o",
			"jsonpath={.status.latestSuccessfulRevision}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(revision).NotTo(BeEmpty())
		endpoint, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.status.endpoint}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint).To(Equal(agentURL), "the gateway URL, as for every other agent")
	})

	It("defaults a Custom harness into agent-sandbox on kagent 1.0, where it becomes Ready", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: byo-on-v1
  namespace: %s
spec:
  harness:
    type: Custom
    image: %s
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, testNamespace, e2eImage("harness-echo")))
		// The webhook flips sandbox.enabled on (kagent's byo Harness cannot run an Agent Runtime
		// Contract image); the harness facet defers to the sandbox, which then comes up.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "byo-on-v1", "-o",
				`jsonpath={.spec.sandbox.enabled}|{.status.conditions[?(@.type=="HarnessReady")].reason}|{.status.conditions[?(@.type=="SandboxReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("true|SandboxOwnsHarness|True"), out)
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "byo-on-v1", "--wait=false"))
	})

	It("answers message/send through the gateway via a kagent Session per session, bridged to A2A gRPC", func() {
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
		Expect(instB).NotTo(Equal(instA), "one kagent Session per conversation")

		By("deleting session A deletes its instance and the router answers 410 afterwards")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "agentsession", sessionA, "--subresource=status",
			"--type=merge", "-p", fmt.Sprintf(`{"status":{"endedAt":"%s"}}`, time.Now().UTC().Format(time.RFC3339))))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			status, _ := send("ctx-a", "after the end")
			g.Expect(status).To(Equal(410))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
	})

	It("streams message/stream through the gateway as server-sent events, bridged from the kagent Session's A2A gRPC stream", func() {
		body := `{"jsonrpc":"2.0","id":"s1","method":"message/stream","params":{"message":{"role":"user","messageId":"m-s1","contextId":"ctx-stream",` +
			`"parts":[{"kind":"text","text":"e2e-m4b-stream"}]}}}`
		script := fmt.Sprintf(`curl -sS -N -m 120 -o /tmp/sse -w '%%{content_type}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -H "Accept: text/event-stream" -d '%s'; echo; cat /tmp/sse`, agentURL, body)
		var out string
		Eventually(func(g Gomega) {
			result, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(HavePrefix("text/event-stream"), "content-type line: %.80s", result)
			g.Expect(result).To(ContainSubstring(`"kind":"status-update"`), result)
			g.Expect(result).To(ContainSubstring(`"final":true`), result)
			g.Expect(result).To(ContainSubstring("mockllm-echo: e2e-m4b-stream"), result)
			out = result
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		frames := strings.Count(out, "data: ")
		Expect(frames).To(BeNumerically(">=", 2), "a stream is more than one event: %s", out)
		Expect(out).To(ContainSubstring(`"contextId":"ctx-stream"`), "the client's contextId is restored on every event")
		Expect(out).NotTo(ContainSubstring(`"error"`), out)
	})

	It("holds the Agent Runtime Contract through the gateway (ARC-1..8), as M25 checks the other shapes", func() {
		By("port-forwarding the gateway, so the checker runs exactly as cmd/agent-conformance would")
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		port := l.Addr().(*net.TCPAddr).Port
		Expect(l.Close()).To(Succeed())
		portForward := exec.Command("kubectl", "-n", "agentidp-system", "port-forward", "svc/agentidp-gateway", fmt.Sprintf("%d:80", port))
		portForward.Stdout, portForward.Stderr = GinkgoWriter, GinkgoWriter
		Expect(portForward.Start()).To(Succeed())
		DeferCleanup(func() {
			_ = portForward.Process.Kill()
			_ = portForward.Wait()
		})
		Eventually(func() error {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
			if err == nil {
				_ = c.Close()
			}
			return err
		}, 30*time.Second, time.Second).Should(Succeed())

		path := fmt.Sprintf("/a2a/%s/%s/", testNamespace, agentName)
		var rep conformance.Report
		Eventually(func(g Gomega) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			rep = conformance.Run(ctx, &http.Client{Timeout: 90 * time.Second}, fmt.Sprintf("http://127.0.0.1:%d%s", port, path),
				conformance.Options{ExpectedURL: gatewayEndpoint + path, Token: gatewayToken()})
			g.Expect(rep.Conformant()).To(BeTrue(), rep.String())
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
		_, _ = fmt.Fprint(GinkgoWriter, rep.String())
		for _, r := range rep.Results {
			if !r.Passed {
				_, _ = fmt.Fprintf(GinkgoWriter, "SHOULD not met on kagent v1: %s %s (%s)\n", r.ID, r.Title, r.Detail)
			}
		}
	})
})
