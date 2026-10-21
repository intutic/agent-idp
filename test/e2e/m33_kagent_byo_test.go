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
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// m33LocalRegistry is the host side of the kind lane's kind-registry (hack/kind/bootstrap.sh),
// which kagent's atelet pulls byo Harness images from.
func m33LocalRegistry() string {
	if r := os.Getenv("E2E_LOCAL_REGISTRY"); r != "" {
		return r
	}
	return "localhost:5001"
}

// m33Pinned resolves name:dev in the local registry to the digest-pinned reference a kagent byo
// Harness runs (bootstrap pushed it there).
func m33Pinned(name string) string {
	registry := m33LocalRegistry()
	req, err := http.NewRequest(http.MethodHead, fmt.Sprintf("http://%s/v2/%s/manifests/dev", registry, name), nil)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Accept", strings.Join([]string{"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json"}, ", "))
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred(), "the kind lane's local registry (hack/kind/bootstrap.sh) at %s", registry)
	_ = resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "%s:dev is not in %s: bootstrap pushes it (LOCAL_REGISTRY_IMAGES)", name, registry)
	digest := resp.Header.Get("Docker-Content-Digest")
	Expect(digest).To(HavePrefix("sha256:"))
	return registry + "/" + name + "@" + digest
}

// M33: harnesses of the platform's own run on kagent 1.0 as kagent byo Harnesses. An agent with
// sandbox.enabled: false — a Custom image, or a HarnessClass whose image carries
// arc-kagent-bridge (capabilities.kagentBYO) — renders a byo Harness running the bridge, which
// serves kagent's side (A2A gRPC, readiness, kagent's task store) and runs the harness behind it
// with the Agent Runtime Contract's environment built from kagent's config. Each conversation is
// a kagent Session, reached through the gateway like a Declarative agent's; the model call
// carries the session's own LiteLLM key (apiKeyPassthrough, added by the bridge's model proxy),
// and a RemoteMCPServer tool reaches the harness as TOOL_* and is called when the model asks.
var _ = Describe("M33: kagent 1.0 byo Harnesses (a Custom image and a HarnessClass harness run through arc-kagent-bridge, call their tool, and bill each session's own key)", Ordered, func() {
	const (
		testNamespace = "e2e-m33"
		byoClass      = "m33-langgraph-byo"
		mockMCPURL    = "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"
	)
	kagentV1 := false
	// started bounds the usage rows the spec reads: an earlier run's sessions of the same agent
	// keep their rows after its namespace is gone.
	var started time.Time

	// agent renders a byo agent of harnessBlock bound to its own RemoteMCPServer (the chart's
	// mock-mcp) through its own ToolBinding (named as m31Ask expects).
	agent := func(name, harnessBlock string) string {
		return fmt.Sprintf(`---
apiVersion: api.kagent.dev/v1alpha3
kind: RemoteMCPServer
metadata: {name: %[3]s, namespace: %[2]s}
spec: {description: "M33 mock MCP tool", url: %[5]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata: {name: %[1]s-binding, namespace: %[2]s}
spec:
  agentRef: %[1]s
  toolRef: {kind: RemoteMCPServer, name: %[3]s}
  credentialSource: secret
  secretRef: m33-mcp-token
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  harness:
%[4]s
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m33-key}
  sandbox: {enabled: false}
  tools:
  - {name: %[3]s, kind: RemoteMCPServer, toolBindingRef: %[1]s-binding}
`, name, testNamespace, name+"-mcp", harnessBlock, mockMCPURL)
	}
	harnessReady := func(name string) {
		By("waiting for " + name + "'s byo Harness: kagent compiles its template's golden snapshot")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", name,
				"-o", `jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}/{.status.conditions[?(@.type=="HarnessReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True/AgentReady"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	}
	send := func(name, contextID, text string) string {
		endpoint := waitForGatewayEndpointM15(testNamespace, name, m31GatewayEndpoint)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"v1","method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m-%d","contextId":"%s","parts":[{"text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
		var reply string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "300",
				"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring(`"error"`))
			g.Expect(out).To(ContainSubstring("TASK_STATE_COMPLETED"), out)
			reply = out
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return reply
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "get", "crd", "agenttemplates.api.kagent.dev"))
		kagentV1 = err == nil
		if !kagentV1 {
			Skip("kagent byo Harnesses are kagent 1.0's; on kagent 0.10 a Custom harness with sandbox.enabled: false is a BYO Agent (M29)")
		}
		started = time.Now().Truncate(time.Second)
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")

		langgraph := m33Pinned("harness-langgraph")
		repository, digest, _ := strings.Cut(langgraph, "@")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata: {name: %[4]s}
spec:
  description: LangGraph, pinned by digest in the kind lane's registry, runnable as a kagent byo Harness
  image: {repository: %[5]s, digest: %[6]s}
  capabilities: {toolCalling: true, toolProtocols: [mcp], kagentBYO: true}
  defaults: {command: [python3, /app/main.py]}
---
apiVersion: v1
kind: Secret
metadata: {name: m33-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: v1
kind: Secret
metadata: {name: m33-mcp-token, namespace: %[1]s}
stringData: {api-key: %[2]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, testNamespace, m31MCPToken, curlPodNameM15, byoClass, repository, digest) +
			agent("byo-echo", "    type: Custom\n    image: "+m33Pinned("harness-echo")+"\n    command: [/harness-echo]") +
			agent("byo-langgraph", "    type: "+byoClass))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if !kagentV1 {
			return
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "harnessclass", byoClass, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,toolbindings,agentsessions,harnesses.api.kagent.dev,agenttemplates.api.kagent.dev,remotemcpservers.api.kagent.dev", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M33 objects:\n%s\n", out)
		}
	})

	It("admits a byo agent only with a digest-pinned image and its command", func() {
		cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: tagged, namespace: %s}
spec:
  harness: {type: Custom, image: %s, command: [/harness-echo]}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m33-key}
  sandbox: {enabled: false}
`, testNamespace, m33LocalRegistry()+"/harness-echo:dev"))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out + err.Error()).To(ContainSubstring("a kagent byo Harness runs a digest-pinned image"))
	})

	It("a Custom image runs as a byo Harness through arc-kagent-bridge, answers in kagent's task, and calls its tool", func() {
		harnessReady("byo-echo")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "harnesses.api.kagent.dev", "byo-echo-harness", "-o", "json"))
		Expect(err).NotTo(HaveOccurred())
		var h struct {
			Spec struct {
				BYO      *struct{} `json:"byo"`
				Workload struct {
					Command []string `json:"command"`
					Args    []string `json:"args"`
				} `json:"workload"`
			} `json:"spec"`
		}
		Expect(json.Unmarshal([]byte(out), &h)).To(Succeed())
		Expect(h.Spec.BYO).NotTo(BeNil(), "a byo Harness, not kagent's own runtime")
		Expect(h.Spec.Workload.Command).To(Equal([]string{"/usr/local/bin/arc-kagent-bridge"}))
		Expect(h.Spec.Workload.Args).To(Equal([]string{"--", "/harness-echo"}))

		By("the harness answers in the task kagent assigned, which kagent's store then finds")
		reply := send("byo-echo", "m33-echo", "hello byo")
		Expect(reply).To(ContainSubstring("mockllm-echo:"))
		var sent struct {
			Result struct {
				Task struct {
					ID        string `json:"id"`
					ContextID string `json:"contextId"`
				} `json:"task"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &sent)).To(Succeed(), reply)
		Expect(sent.Result.Task.ContextID).To(Equal("m33-echo"))
		task := send("byo-echo", "m33-echo", "again")
		Expect(task).To(ContainSubstring(`"contextId":"m33-echo"`))
		endpoint := waitForGatewayEndpointM15(testNamespace, "byo-echo", m31GatewayEndpoint)
		got, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "60",
			"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json",
			"-d", fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"GetTask","params":{"id":"%s"}}`, sent.Result.Task.ID)))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(ContainSubstring(`"id":"`+sent.Result.Task.ID+`"`), "kagent's task store holds the bridge's task")
		Expect(got).To(ContainSubstring("TASK_STATE_COMPLETED"))

		By("the model asks for the RemoteMCPServer's tool; the harness calls it with the brokered token")
		m31Ask(testNamespace, "byo-echo", "mock-mcp-echo", 5*time.Minute)
	})

	It("a HarnessClass harness (LangGraph) runs as a byo Harness and calls its tool", func() {
		harnessReady("byo-langgraph")
		m31Ask(testNamespace, "byo-langgraph", "mock-mcp-echo", 8*time.Minute)
	})

	It("bills each conversation's model calls to that session's own key (the bridge adds the bearer kagent passes through)", func() {
		agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, "byo-echo")
		Eventually(func(g Gomega) {
			names, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-l", "platform.agentidp.io/agent=byo-echo",
				"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			sessions := strings.Fields(names)
			g.Expect(sessions).NotTo(BeEmpty())
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c",
				fmt.Sprintf(`SELECT DISTINCT session FROM usage_events WHERE agent = '%s' AND meter = 'tokens_in' AND source = 'litellm' AND ts >= to_timestamp(%d);`, agentAlias, started.Unix())))
			g.Expect(err).NotTo(HaveOccurred())
			rows := strings.Fields(out)
			g.Expect(rows).NotTo(BeEmpty(), "no metered model call for %s yet", agentAlias)
			for _, s := range rows {
				g.Expect(sessions).To(ContainElement(s), "every metered call names one of the agent's sessions: the session key's alias carries it")
			}
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
