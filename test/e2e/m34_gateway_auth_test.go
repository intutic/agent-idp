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

// M34: the gateway authenticates callers (P7, agentgateway.inboundAuth mode jwt). An agent's A2A
// route answers 401 to a call without a token, with one that does not verify, and with one for
// another audience; a workload's projected service-account token and a person's Dex ID token for
// the gateway's client are accepted. The agent's card stays anonymous. The harness never sees the
// caller's Authorization; the conversation records the verified caller (AgentSession
// spec.caller) and is refused to anyone else.
var _ = Describe("M34: gateway inbound auth (JWT on every agent route, anonymous cards, the caller recorded on and holding its conversation)", Ordered, func() {
	const (
		testNamespace   = "e2e-m34"
		agentName       = "guarded"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		apiURL          = "https://agentidp-api.agentidp-system.svc.cluster.local:8091"
		intruder        = "e2e-gateway-intruder"
	)
	agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)
	dexUp := false

	// call POSTs body to the agent with the given Authorization value ("" sends none) and
	// returns the HTTP status and the body.
	call := func(auth, body string) (int, string) {
		args := []string{"-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "60",
			"-o", "/tmp/out", "-w", "%{http_code}", "-X", "POST", agentURL, "-H", "Content-Type: application/json", "-d", body}
		if auth != "" {
			args = append(args, "-H", "Authorization: "+auth)
		}
		code, err := utils.Run(exec.Command("kubectl", args...))
		Expect(err).NotTo(HaveOccurred())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
		var status int
		_, _ = fmt.Sscanf(strings.TrimSpace(code), "%d", &status)
		return status, out
	}
	send := func(contextID, text string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
	}
	// answered calls until the agent answers (a cold sandbox answers 503 first) and returns the reply.
	answered := func(auth, body string) string {
		var reply string
		Eventually(func(g Gomega) {
			status, out := call(auth, body)
			g.Expect(status).To(Equal(200), out)
			g.Expect(out).To(ContainSubstring("mockllm-echo:"))
			reply = out
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return reply
	}
	dexToken := func(client string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sSk", "-m", "20",
			apiURL+"/dex/token", "-d", "grant_type=password", "-d", "client_id="+client,
			"-d", "username=alice@example.com", "-d", "password=alice", "-d", "scope=openid email"))
		Expect(err).NotTo(HaveOccurred())
		var tokens struct {
			IDToken string `json:"id_token"`
		}
		Expect(json.Unmarshal([]byte(out), &tokens)).To(Succeed(), out)
		Expect(tokens.IDToken).NotTo(BeEmpty(), out)
		return tokens.IDToken
	}
	caller := func(contextID string) string {
		var out string
		Eventually(func(g Gomega) {
			var err error
			out, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				fmt.Sprintf(`jsonpath={range .items[?(@.spec.contextId=="%s")]}{.spec.caller.subject}|{.spec.caller.issuer}{end}`, contextID)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		return out
	}

	BeforeAll(func() {
		out, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deploy", "dex", "--ignore-not-found", "-o", "name"))
		dexUp = strings.Contains(out, "dex")
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m34-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[2]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  harness:
    type: Custom
    image: %[4]s
    env: [{name: ECHO_DEBUG_HEADERS, value: "1"}]
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m34-key}
  sandbox: {enabled: true}
`, testNamespace, curlPodNameM15, agentName, e2eImage("harness-echo")))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", gatewayCallerNamespace, "delete", "serviceaccount", intruder, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,agentgatewaypolicies,httproutes", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M34 objects:\n%s\n", out)
		}
	})

	It("guards the agent's route with a Strict JWT policy the gateway has attached, and leaves its card anonymous", func() {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentgatewaypolicy", agentName+"-a2a-auth",
			"-o", `jsonpath={.spec.traffic.jwtAuthentication.mode} {.spec.targetRefs[0].name} {.status.ancestors[0].conditions[?(@.type=="Attached")].status}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("Strict " + agentName + "-a2a True"))

		card := curlGatewayM15(testNamespace, agentURL+".well-known/agent-card.json", "")
		Expect(card).To(ContainSubstring(`"name"`), "the card needs no token")
	})

	It("refuses a call with no token, a token that does not verify, and a token for another audience (401)", func() {
		gatewayToken() // the caller's service account exists from here on
		for name, auth := range map[string]string{
			"no token":       "",
			"garbage":        "Bearer not-a-jwt",
			"forged":         "Bearer eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhdHRhY2tlciJ9.c2lnbmF0dXJl",
			"other audience": "Bearer " + strings.TrimSpace(mustRun("kubectl", "-n", gatewayCallerNamespace, "create", "token", gatewayCaller, "--audience", "some-other-service")),
		} {
			status, out := call(auth, send("m34-refused", "should not arrive"))
			Expect(status).To(Equal(401), "%s: %s", name, out)
		}
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o", "name"))
		Expect(out).To(BeEmpty(), "a refused call reaches neither the ext-proc nor the agent")
	})

	It("accepts a workload's token, keeps it from the harness, and records the caller on the conversation", func() {
		reply := answered("Bearer "+gatewayToken(), send("m34-workload", "hello from a workload"))
		var v struct {
			Result struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
		headers, _ := v.Result.Metadata["headers"].([]any)
		Expect(headers).NotTo(BeEmpty(), "harness-echo reports the header names it saw (ECHO_DEBUG_HEADERS)")
		Expect(headers).NotTo(ContainElement("authorization"), "the caller's credential is the gateway's, never the agent's")
		Expect(headers).To(ContainElement("x-agentidp-session"))

		Expect(caller("m34-workload")).To(HavePrefix("system:serviceaccount:"+gatewayCallerNamespace+":"+gatewayCaller+"|"),
			"the session names the service account the token belongs to")
	})

	It("refuses the conversation to another caller, who may start one of their own", func() {
		other := callerToken(gatewayCallerNamespace, intruder)
		status, out := call("Bearer "+other, send("m34-workload", "let me in"))
		Expect(status).To(Equal(403), out)
		Expect(out).To(ContainSubstring("belongs to another caller"))

		answered("Bearer "+other, send("m34-intruder-own", "my own conversation"))
		Expect(caller("m34-intruder-own")).To(HavePrefix("system:serviceaccount:" + gatewayCallerNamespace + ":" + intruder + "|"))
	})

	It("accepts a person's Dex ID token for the gateway's client, and not a console token", func() {
		if !dexUp {
			Skip("no bundled Dex (chart value dex.enabled; dev-values enables it)")
		}
		answered("Bearer "+dexToken(gatewayAudience), send("m34-person", "hello from alice"))
		Expect(caller("m34-person")).To(HaveSuffix("/dex"), "the caller is Dex's user, issued by Dex")

		status, out := call("Bearer "+dexToken("agentidp-console"), send("m34-console", "wrong audience"))
		Expect(status).To(Equal(401), "a console token is not a gateway token: %s", out)
	})
})

// mustRun runs a command and returns its output, failing the spec on error.
func mustRun(name string, args ...string) string {
	out, err := utils.Run(exec.Command(name, args...))
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return out
}
