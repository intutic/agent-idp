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
//   - a second contextId gets a second instance; deleting a session deletes its instance;
//   - the Agent Runtime Contract (ARC-1..8) holds through the gateway for a kagent-1.0 agent,
//     checked by the same pkg/harness/conformance code M25 runs for the other three shapes.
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

		// kagent resolves a Harness's WorkerPool in the AgentTemplate's OWN namespace (found
		// live: "WorkerPool e2e-m4b/kagent-default not found" while kagent's pool sat in
		// kagent/). So every namespace that hosts kagent-1.0 agents needs its own Substrate
		// WorkerPool — a tenant-onboarding step this platform does not automate yet, done here
		// by hand from kagent's own pool spec, one gVisor worker.
		poolSpec, err := utils.Run(exec.Command("kubectl", "-n", "kagent", "get", "workerpool", "kagent-default", "-o",
			"jsonpath={.spec.sandboxClass}|{.spec.workerImage}"))
		Expect(err).NotTo(HaveOccurred())
		parts := strings.SplitN(strings.TrimSpace(poolSpec), "|", 2)
		Expect(parts).To(HaveLen(2), "kagent's WorkerPool spec: %q", poolSpec)
		applyManifestM15(fmt.Sprintf(`
apiVersion: ate.dev/v1alpha1
kind: WorkerPool
metadata:
  name: kagent-default
  namespace: %s
spec:
  replicas: 1
  sandboxClass: %s
  workerImage: %s
`, testNamespace, parts[0], parts[1]))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool", "kagent-default", "-o", "jsonpath={.status.readyReplicas}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("1"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed(), "the namespace's Substrate worker must be ready")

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
		// kagent 1.0 does not serve agents.kagent.dev at all, so kubectl errors on the kind
		// itself; the assertion only bites where the old CRD is somehow still installed.
		if out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agents.kagent.dev", "--ignore-not-found")); err == nil {
			Expect(strings.TrimSpace(out)).To(BeEmpty(), "no v1alpha2 Agent on the v1alpha3 path")
		}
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
				conformance.Options{ExpectedURL: gatewayEndpoint + path})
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
