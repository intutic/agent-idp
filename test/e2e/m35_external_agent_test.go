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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M35: External agents (P8). An A2A agent that runs off the platform — here harness-echo in a
// namespace of its own, serving TLS from a cert-manager CA and requiring a bearer of its own,
// standing in for a partner's agent — is registered as a ManagedAgent of harness.type External.
// Nothing runs for it on the platform; the gateway fronts its URL with its CA and credential, on
// the same caller-authenticated route every agent has. Its card's skills reach the platform's
// card, a guardrail blocks at the gateway, the caller's token and the platform's x-agentidp-*
// headers never reach it, every call is metered as a2a_calls, its risk names it off-platform,
// and its tenant's residency decides whether it is routed at all. Its model calls go to the
// platform's router through the gateway's /llm/v1 route with the virtual key the platform issued
// it (status.modelAccess); M35b holds that key to its cost ceiling.
var _ = Describe("M35: External agents (an A2A agent off the platform, fronted by the gateway with its own TLS and credential)", Ordered, func() {
	const (
		testNamespace   = "e2e-m35"
		remoteNamespace = "e2e-m35-remote"
		agentName       = "remote"
		tenantName      = "e2e-m35-tenant"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		remoteHost      = "remote-echo." + remoteNamespace + ".svc.cluster.local"
		remotePort      = 9443
	)
	agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)
	agentAlias := "ma-" + testNamespace + "-" + agentName
	remoteToken := fmt.Sprintf("m35-remote-%d", time.Now().UnixNano())
	var started time.Time

	// call POSTs body to the agent through the gateway with the given Authorization value ("" sends
	// none) and extra headers, and returns the HTTP status and the body.
	call := func(auth, body string, headers ...string) (int, string) {
		args := []string{"-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "60",
			"-o", "/tmp/out", "-w", "%{http_code}", "-X", "POST", agentURL, "-H", "Content-Type: application/json", "-d", body}
		if auth != "" {
			args = append(args, "-H", "Authorization: "+auth)
		}
		for _, h := range headers {
			args = append(args, "-H", h)
		}
		code, err := utils.Run(exec.Command("kubectl", args...))
		Expect(err).NotTo(HaveOccurred())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
		status, _ := strconv.Atoi(strings.TrimSpace(code))
		return status, out
	}
	send := func(contextID, text string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
	}
	type reply struct {
		Result struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"result"`
	}
	// answered calls until the agent answers and returns the reply.
	answered := func(body string, headers ...string) reply {
		var r reply
		Eventually(func(g Gomega) {
			status, out := call("Bearer "+gatewayToken(), body, headers...)
			g.Expect(status).To(Equal(200), out)
			g.Expect(out).To(ContainSubstring("mockllm-echo:"), "the remote answered with the platform's model, through /llm/v1 and its key")
			g.Expect(json.Unmarshal([]byte(out), &r)).To(Succeed(), out)
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		return r
	}
	field := func(ns, kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}
	condition := func(t string) string {
		return field(testNamespace, "managedagent", agentName, fmt.Sprintf(`{.status.conditions[?(@.type=="%s")].status}/{.status.conditions[?(@.type=="%s")].reason}`, t, t))
	}
	// syncModelKey hands the remote the virtual key the platform issued the agent, as its owner
	// would, and restarts it to read the key.
	syncModelKey := func() {
		var key string
		Eventually(func(g Gomega) {
			secret := field(testNamespace, "managedagent", agentName, "{.status.modelAccess.apiKeySecret}")
			g.Expect(secret).NotTo(BeEmpty(), "the platform issues an External agent with a model its key")
			raw := field(testNamespace, "secret", secret, "{.data.api-key}")
			b, err := base64.StdEncoding.DecodeString(raw)
			g.Expect(err).NotTo(HaveOccurred())
			key = string(b)
			g.Expect(key).NotTo(BeEmpty())
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: remote-model-key, namespace: %s}
stringData: {api-key: %q}
`, remoteNamespace, key))
		_, _ = utils.Run(exec.Command("kubectl", "-n", remoteNamespace, "rollout", "restart", "deployment/remote-echo"))
		_, err := utils.Run(exec.Command("kubectl", "-n", remoteNamespace, "rollout", "status", "deployment/remote-echo", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
	}
	setTenantResidency := func(residency string) {
		_, err := utils.Run(exec.Command("kubectl", "patch", "tenant", tenantName, "--type=merge", "-p", fmt.Sprintf(`{"spec":{"residency":%q}}`, residency)))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeAll(func() {
		started = time.Now()
		for _, ns := range []string{testNamespace, remoteNamespace} {
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
			Expect(err).NotTo(HaveOccurred())
		}
		// The chart's agentgateway.externalEgress (dev-values) opens 9443 to namespaces with this label.
		_, err := utils.Run(exec.Command("kubectl", "label", "ns", remoteNamespace, "agentidp.io/e2e-external-agent=true"))
		Expect(err).NotTo(HaveOccurred())
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))

		By("issuing the remote agent's server certificate from a CA of its own")
		applyManifestM15(fmt.Sprintf(`
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: selfsigned, namespace: %[1]s}
spec: {selfSigned: {}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: remote-ca, namespace: %[1]s}
spec:
  isCA: true
  commonName: m35-remote-ca
  secretName: remote-ca
  privateKey: {algorithm: ECDSA, size: 256}
  issuerRef: {name: selfsigned, kind: Issuer}
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: remote-ca, namespace: %[1]s}
spec: {ca: {secretName: remote-ca}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: remote-echo, namespace: %[1]s}
spec:
  secretName: remote-echo-tls
  dnsNames: [%[2]s, remote-echo.%[1]s.svc]
  issuerRef: {name: remote-ca, kind: Issuer}
`, remoteNamespace, remoteHost))
		_, err = utils.Run(exec.Command("kubectl", "-n", remoteNamespace, "wait", "--for=condition=Ready", "certificate/remote-echo", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		caBundle := field(remoteNamespace, "secret", "remote-echo-tls", `{.data.ca\.crt}`)
		Expect(caBundle).NotTo(BeEmpty())

		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[4]s}
spec: {residency: US}
---
apiVersion: v1
kind: Secret
metadata: {name: remote-ca, namespace: %[1]s}
data: {ca.crt: %[2]s}
---
apiVersion: v1
kind: Secret
metadata: {name: remote-token, namespace: %[1]s}
stringData: {token: %[3]q}
---
apiVersion: v1
kind: Secret
metadata: {name: remote-inbound, namespace: %[5]s}
stringData: {token: %[3]q}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: block}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[6]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[7]s, namespace: %[1]s}
spec:
  tenantRef: %[4]s
  harness:
    type: External
    external:
      url: https://%[8]s:%[9]d/
      auth: {bearerTokenSecretRef: {name: remote-token, key: token}}
      tls: {caSecretRef: {name: remote-ca}}
      residency: US
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
`, testNamespace, caBundle, remoteToken, tenantName, remoteNamespace, curlPodNameM15, agentName, remoteHost, remotePort))

		By("running the remote agent: harness-echo over TLS, requiring its own bearer, its model the platform's through the gateway")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: remote-model-key, namespace: %[1]s}
stringData: {api-key: pending}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: remote-echo, namespace: %[1]s}
spec:
  replicas: 1
  selector: {matchLabels: {app: remote-echo}}
  template:
    metadata: {labels: {app: remote-echo}}
    spec:
      containers:
      - name: echo
        image: %[2]s
        ports: [{containerPort: %[3]d}]
        env:
        - {name: PORT, value: "%[3]d"}
        - {name: ARC_TLS_CERT_FILE, value: /tls/tls.crt}
        - {name: ARC_TLS_KEY_FILE, value: /tls/tls.key}
        - {name: ARC_INBOUND_TOKEN, valueFrom: {secretKeyRef: {name: remote-inbound, key: token}}}
        - {name: AGENTIDP_A2A_URL, value: "https://%[4]s:%[3]d/"}
        - {name: AGENTIDP_MODEL_BASE_URL, value: "%[5]s/llm/v1"}
        - {name: AGENTIDP_MODEL_NAME, value: mockllm}
        - {name: AGENTIDP_MODEL_API_KEY, valueFrom: {secretKeyRef: {name: remote-model-key, key: api-key}}}
        - {name: ECHO_DEBUG_HEADERS, value: "1"}
        volumeMounts: [{name: tls, mountPath: /tls, readOnly: true}]
      volumes: [{name: tls, secret: {secretName: remote-echo-tls}}]
---
apiVersion: v1
kind: Service
metadata: {name: remote-echo, namespace: %[1]s}
spec:
  selector: {app: remote-echo}
  ports: [{port: %[3]d, targetPort: %[3]d}]
`, remoteNamespace, e2eImage("harness-echo"), remotePort, remoteHost, gatewayEndpoint))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		syncModelKey()

		By("waiting for the agent to be Ready: the gateway fronting it is what makes it so")
		Eventually(func(g Gomega) {
			g.Expect(condition("GatewayReady")).To(Equal("True/RouteAccepted"))
			g.Expect(condition("Ready")).To(HavePrefix("True/"))
		}, 4*time.Minute, 3*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		for _, ns := range []string{testNamespace, remoteNamespace} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentcards,agentsessions,agentgatewaybackends,httproutes", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M35 objects:\n%s\n", out)
			logs, _ := utils.Run(exec.Command("kubectl", "-n", remoteNamespace, "logs", "deployment/remote-echo", "--tail=50"))
			_, _ = fmt.Fprintf(GinkgoWriter, "remote-echo logs:\n%s\n", logs)
		}
	})

	It("runs nothing for it on the platform: every facet stands aside but the gateway and its model key", func() {
		Expect(condition("HarnessReady")).To(Equal("True/ExternalHarness"))
		Expect(condition("SandboxReady")).To(Equal("True/ExternalHarness"))
		Expect(condition("NetworkReady")).To(Equal("True/ExternalHarness"))
		Expect(condition("GuardrailReady")).To(Equal("True/EnforcedAtGateway"))
		Expect(condition("ModelReady")).To(Equal("True/VirtualKeyIssued"))
		Expect(field(testNamespace, "managedagent", agentName, "{.status.endpoint}")).To(Equal(agentURL))
		Expect(field(testNamespace, "managedagent", agentName, "{.status.modelAccess.baseURL}")).To(Equal(gatewayEndpoint + "/llm/v1"))
		Expect(field(testNamespace, "managedagent", agentName, "{.status.modelAccess.model}")).To(Equal("mockllm"), "the model the key may call")
		pods, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(pods)).To(ConsistOf("pod/"+curlPodNameM15), "no harness, sandbox or guardian of the agent's runs here")
	})

	It("serves its own card's skills on the platform's card, at the gateway's address, anonymously, and scores it off-platform", func() {
		Eventually(func(g Gomega) {
			g.Expect(field(testNamespace, "agentcard", agentName, `{.status.conditions[?(@.type=="RemoteCardFetched")].status}`)).To(Equal("True"))
			g.Expect(field(testNamespace, "agentcard", agentName, "{.status.endpoint}")).To(Equal(agentURL))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		Expect(field(testNamespace, "agentcard", agentName, "{.status.remote.skills[*].id}")).To(Equal("answer"))
		Expect(field(testNamespace, "agentcard", agentName, "{.status.remote.protocolVersions}")).To(Equal(`["0.3","1.0"]`))
		Expect(field(testNamespace, "agentcard", agentName, "{.status.riskFactors}")).To(ContainSubstring("runs off the platform (+15)"))

		var card struct {
			URL    string `json:"url"`
			Skills []struct {
				ID string `json:"id"`
			} `json:"skills"`
			SupportedInterfaces []struct {
				URL string `json:"url"`
			} `json:"supportedInterfaces"`
		}
		Eventually(func(g Gomega) {
			doc := curlGatewayM15(testNamespace, agentURL+".well-known/agent-card.json", "")
			g.Expect(json.Unmarshal([]byte(doc), &card)).To(Succeed(), doc)
			g.Expect(card.Skills).NotTo(BeEmpty(), doc)
			g.Expect(doc).NotTo(ContainSubstring(remoteHost), "callers reach the agent at the gateway, never around it")
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		Expect(card.URL).To(Equal(agentURL))
		Expect(card.Skills[0].ID).To(Equal("answer"))
		Expect(card.SupportedInterfaces).To(HaveLen(2))
	})

	It("carries a caller's turn to it with its own credential, and nothing of the caller's or the platform's", func() {
		status, out := call("", send("m35-anon", "hello"))
		Expect(status).To(Equal(401), "an External agent's route needs a caller's token like any agent's: %s", out)

		r := answered(send("m35-turn", "hello from the platform"), "x-agentidp-session: forged-session", "x-agentidp-agent: other/agent")
		headers, _ := r.Result.Metadata["headers"].([]any)
		Expect(headers).To(ContainElement("authorization"), "the gateway presents the agent's own bearer, which the remote requires")
		Expect(headers).NotTo(ContainElements("x-agentidp-session", "x-agentidp-agent"),
			"neither the platform's session headers nor a caller's forgery of them reach an agent off the platform")

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				`jsonpath={range .items[?(@.spec.contextId=="m35-turn")]}{.spec.caller.subject}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("system:serviceaccount:"+gatewayCallerNamespace+":"+gatewayCaller), "the conversation is the caller's")
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("checking the remote refuses a call without its own bearer: the gateway's is what got through")
		code, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sk", "-m", "20",
			"-o", "/dev/null", "-w", "%{http_code}", "-X", "POST", fmt.Sprintf("https://%s:%d/", remoteHost, remotePort),
			"-H", "Content-Type: application/json", "-d", send("m35-direct", "around the gateway")))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(code)).To(Equal("401"))
	})

	It("applies the agent's guardrails at the gateway: a secret never leaves the platform", func() {
		before := answered(send("m35-guard", "first"))
		status, out := call("Bearer "+gatewayToken(), send("m35-guard", "my key is AKIAIOSFODNN7EXAMPLE"))
		Expect(status).To(Equal(403), out)
		after := answered(send("m35-guard", "second"))
		b, _ := strconv.Atoi(fmt.Sprint(before.Result.Metadata["handled"]))
		a, _ := strconv.Atoi(fmt.Sprint(after.Result.Metadata["handled"]))
		Expect(a).To(Equal(b+1), "the blocked turn never reached the remote")
	})

	It("meters every call into it as a2a_calls, and its model use on its own key", func() {
		psql := func(query string) string {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query))
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		Eventually(func(g Gomega) {
			calls, _ := strconv.Atoi(psql(fmt.Sprintf(`SELECT COUNT(*) FROM usage_events WHERE agent = '%s' AND meter = 'a2a_calls' AND source = 'gateway' AND ts >= to_timestamp(%d);`,
				agentAlias, started.Unix())))
			g.Expect(calls).To(BeNumerically(">=", 3), "one per forwarded send; the blocked one is not")
			tokens, _ := strconv.Atoi(psql(fmt.Sprintf(`SELECT COUNT(*) FROM usage_events WHERE agent = '%s' AND meter = 'tokens_in' AND source = 'litellm' AND ts >= to_timestamp(%d);`,
				agentAlias, started.Unix())))
			g.Expect(tokens).To(BeNumerically(">=", 1), "the remote's model calls are billed to the agent through its key")
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				`jsonpath={range .items[?(@.spec.contextId=="m35-guard")]}{.status.usage.a2aCalls}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			n, _ := strconv.Atoi(out)
			g.Expect(n).To(BeNumerically(">=", 2), "the session's own rollup counts its forwarded sends")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("stops routing to it when its tenant's residency no longer allows it, and refuses an agent that never could", func() {
		By("denying at admission an External agent whose residency the tenant does not allow")
		out, err := utils.Run(exec.Command("sh", "-c", fmt.Sprintf(`cat <<'EOF' | kubectl apply --dry-run=server -f -
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: elsewhere, namespace: %s}
spec:
  tenantRef: %s
  harness: {type: External, external: {url: "https://partner.example/a2a/", residency: EU}}
EOF`, testNamespace, tenantName)))
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("runs in EU, which violates tenant residency"))

		By("moving the tenant to EU: the gateway stops forwarding to the US agent")
		setTenantResidency("EU")
		Eventually(func(g Gomega) {
			g.Expect(condition("GatewayReady")).To(Equal("False/ResidencyDenied"))
			g.Expect(condition("Ready")).To(HavePrefix("False/"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			status, out := call("Bearer "+gatewayToken(), send("m35-eu", "should not leave"))
			g.Expect(status).NotTo(Equal(200), out)
		}, time.Minute, 3*time.Second).Should(Succeed())

		By("moving it back: the agent is routed again (its model key, revoked with the residency, is re-issued)")
		setTenantResidency("US")
		Eventually(func(g Gomega) {
			g.Expect(condition("GatewayReady")).To(Equal("True/RouteAccepted"))
			g.Expect(condition("ModelReady")).To(Equal("True/VirtualKeyIssued"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		syncModelKey()
		answered(send("m35-us", "back in the US"))
	})
})

// M35b: the virtual key an External agent with a model gets is budgeted at its
// guardrails.costCeilingUSD — the platform has no guardian in such an agent's model calls, so
// the router's budget is the ceiling. Served on the gateway's /llm/v1 route, which exposes the
// router's inference API and nothing of its admin API.
var _ = Describe("M35b: an External agent's model key is held to its cost ceiling", Ordered, func() {
	const (
		testNamespace   = "e2e-m35b"
		agentName       = "budgeted"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	var key string

	chat := func(auth, path string) (int, string) {
		args := []string{"-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "60",
			"-o", "/tmp/out", "-w", "%{http_code}", "-X", "POST", gatewayEndpoint + path, "-H", "Content-Type: application/json",
			"-d", `{"model":"mockllm","messages":[{"role":"user","content":"spend a little of the budget please"}]}`}
		if auth != "" {
			args = append(args, "-H", "Authorization: "+auth)
		}
		code, err := utils.Run(exec.Command("kubectl", args...))
		Expect(err).NotTo(HaveOccurred())
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
		status, _ := strconv.Atoi(strings.TrimSpace(code))
		return status, out
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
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
  harness: {type: External, external: {url: "https://partner.example/a2a/"}}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  guardrails: {costCeilingUSD: "0.05"}
`, testNamespace, curlPodNameM15, agentName))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			secret, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.status.modelAccess.apiKeySecret}"))
			g.Expect(strings.TrimSpace(secret)).NotTo(BeEmpty())
			raw, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", strings.TrimSpace(secret), "-o", "jsonpath={.data.api-key}"))
			b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
			g.Expect(err).NotTo(HaveOccurred())
			key = string(b)
			g.Expect(key).NotTo(BeEmpty())
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	It("serves the router's inference API on /llm/v1 to the agent's key, and nothing else", func() {
		status, out := chat("", "/llm/v1/chat/completions")
		Expect(status).To(Equal(401), "the key is the route's credential: %s", out)
		status, out = chat("Bearer "+key, "/llm/key/info")
		Expect(status).To(Equal(404), "the router's admin API is not on the gateway: %s", out)
		Eventually(func(g Gomega) {
			status, out := chat("Bearer "+key, "/llm/v1/chat/completions")
			g.Expect(status).To(Equal(200), out)
			g.Expect(out).To(ContainSubstring("mockllm-echo:"))
		}, time.Minute, 3*time.Second).Should(Succeed())
	})

	It("refuses the key's calls once its spend reaches the cost ceiling", func() {
		var status int
		var out string
		Eventually(func(g Gomega) {
			status, out = chat("Bearer "+key, "/llm/v1/chat/completions")
			g.Expect(status).NotTo(Equal(200), "spend past $0.05 at mockllm's $0.01 a token")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		// LiteLLM's status for a spent budget: 422 from v1.104, 429 before; the error type is the
		// constant.
		Expect(status).To(BeElementOf(422, 429), out)
		Expect(out).To(ContainSubstring(`"type":"budget_exceeded"`))
	})
})
