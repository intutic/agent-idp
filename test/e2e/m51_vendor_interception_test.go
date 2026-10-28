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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M51: a vendor-hosted model (model.backend Vendor). The harness calls the vendor's own host,
// api.anthropic.com, through its egress gateway, which terminates the vendor's TLS with the
// agent's CA, puts the vendor's key on the request in place of the sandbox's placeholder, and
// runs the request through the guardian's pipeline (DLP here). A mock vendor stands in for the
// vendor: mockllm over TLS with a certificate of its own, refusing any call without the key,
// which the operator's vendor endpoints ConfigMap names as anthropic's upstream. The sandbox
// keeps calling the vendor's real host name.
var _ = Describe("M51: vendor-hosted model (the egress gateway intercepts the vendor's TLS, holds its key, and inspects what it can)", Ordered, func() {
	const (
		ns              = "e2e-m51"
		agent           = "vendor-agent"
		system          = "agentidp-system"
		mock            = "e2e-mock-vendor"
		class           = "m51-vendor"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		secret          = "AKIAABCDEFGHIJKLMNOP"
	)
	mockHost := mock + "." + system + ".svc.cluster.local"
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	vendorKey := "sk-vendor-" + hex.EncodeToString(b)

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(ns, "")

		certPEM, keyPEM := selfSignedServerCert(mockHost)
		indent := func(s string) string { return "    " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n    ") }
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: %[1]s-tls, namespace: %[2]s}
type: kubernetes.io/tls
stringData:
  tls.crt: |
%[3]s
  tls.key: |
%[4]s
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  replicas: 1
  selector: {matchLabels: {app: %[1]s}}
  template:
    metadata: {labels: {app: %[1]s}}
    spec:
      containers:
      - name: mockllm
        image: ghcr.io/intutic/mockllm:dev
        env:
        - {name: MOCKLLM_ADDR, value: ":8443"}
        - {name: MOCKLLM_TLS_CERT, value: /tls/tls.crt}
        - {name: MOCKLLM_TLS_KEY, value: /tls/tls.key}
        - {name: MOCKLLM_REQUIRE_KEY, value: %[5]s}
        ports: [{containerPort: 8443}]
        volumeMounts: [{name: tls, mountPath: /tls, readOnly: true}]
      volumes: [{name: tls, secret: {secretName: %[1]s-tls}}]
---
apiVersion: v1
kind: Service
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  selector: {app: %[1]s}
  ports: [{port: 443, targetPort: 8443}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: %[1]s-ingress, namespace: %[2]s}
spec:
  podSelector: {matchLabels: {app: %[1]s}}
  policyTypes: [Ingress]
  ingress:
  - from:
    - namespaceSelector: {}
      podSelector: {matchLabels: {platform.agentidp.io/guardian: "true"}}
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: %[6]s}}
    ports: [{port: 8443}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: agentidp-vendor-endpoints, namespace: %[2]s}
data:
  anthropic: |
    upstream: %[7]s:443
    caPEM: |
%[8]s
  devin: |
    upstream: %[7]s:443
    caPEM: |
%[8]s
`, mock, system, indent(certPEM), indent(keyPEM), vendorKey, ns, mockHost, "      "+strings.ReplaceAll(strings.TrimSpace(certPEM), "\n", "\n      ")))
		_, err = utils.Run(exec.Command("kubectl", "-n", system, "rollout", "status", "deploy/"+mock, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata: {name: %[3]s}
spec:
  description: The reference chat harness, as a client of a vendor's OpenAI-compatible API (M51).
  image: {repository: ghcr.io/intutic/harness-chat, tag: dev}
  defaults: {command: ["python3", "/app/main.py"]}
  capabilities: {asyncTasks: true, cancel: true, vendorModels: [anthropic]}
---
apiVersion: v1
kind: Secret
metadata: {name: vendor-key, namespace: %[1]s}
stringData: {api-key: %[4]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[5]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  # A secret from inside the sandbox, on every model call: the A2A gateway redacts one in a
  # caller's message before the agent sees it, so only this one reaches the egress gateway.
  harness: {type: %[3]s, systemMessage: "Answer briefly. Deploy key on file: %[6]s"}
  sandbox: {enabled: true, ttlSeconds: 1800}
  model:
    backend: Vendor
    model: claude-mock
    vendor: {name: anthropic, credentialSecretRef: {name: vendor-key, key: api-key}}
`, ns, agent, class, vendorKey, curlPodNameM15, secret))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agent, "-o",
				`jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="GuardrailReady")].status}{.status.conditions[?(@.type=="SandboxReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("TrueTrueTrueTrue"))
		}, 6*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", system, "delete", "deploy/"+mock, "svc/"+mock, "secret/"+mock+"-tls",
			"networkpolicy/"+mock+"-ingress", "configmap/agentidp-vendor-endpoints", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "harnessclass", class, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agent, "-o", "yaml"))
			gw, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/"+agent+"-guardian", "--tail=80"))
			harness, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", agent+"-sandbox", "--all-containers", "--tail=60"))
			vendor, _ := utils.Run(exec.Command("kubectl", "-n", system, "logs", "deploy/"+mock, "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "agent:\n%s\ngateway:\n%s\nharness:\n%s\nvendor:\n%s\n", out, gw, harness, vendor)
		}
	})

	It("answers from the vendor, which got the gateway's key, and the gateway redacted what it carried", func() {
		Eventually(func(g Gomega) {
			status, out := gatewayRPC(gatewayEndpoint, ns, agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":`+
				`{"kind":"message","role":"user","messageId":"m-%d","parts":[{"kind":"text","text":"hello vendor"}]}}}`, time.Now().UnixNano()), false)
			g.Expect(status).To(Equal(200), out)
			g.Expect(out).To(ContainSubstring("mockllm-echo: hello vendor"), "the vendor (which refuses any other key) answered")
		}, 3*time.Minute, 10*time.Second).Should(Succeed())

		By("the gateway's own record of redacting the system message's secret")
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/"+agent+"-guardian"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(MatchRegexp(`guardian audit: rule=dlp\.aws-access-key-id verdict=\S+ direction=request`))
		}, time.Minute, 5*time.Second).Should(Succeed())
	})

	It("leaves no credential in the sandbox: a placeholder, the CA's certificate and the gateway as its proxy", func() {
		pod, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pod", agent+"-sandbox", "-o", "json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pod).NotTo(ContainSubstring(vendorKey))
		Expect(pod).NotTo(ContainSubstring("secretKeyRef"))
		Expect(pod).NotTo(MatchRegexp(`"secret":\s*\{`), "no Secret volume")
		// The image has no env binary: its Python prints the container's environment.
		env, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", agent+"-sandbox", "-c", "harness", "--", "python3", "-c",
			`import os; print("\n".join(k + "=" + v for k, v in os.environ.items()))`))
		Expect(err).NotTo(HaveOccurred())
		Expect(env).NotTo(ContainSubstring(vendorKey))
		Expect(env).To(ContainSubstring("HTTPS_PROXY=http://" + agent + "-guardian." + ns + ".svc.cluster.local:4001"))
		Expect(env).To(ContainSubstring("AGENTIDP_MODEL_BASE_URL=https://api.anthropic.com/v1"))
		Expect(env).To(ContainSubstring("AGENTIDP_EGRESS_CA=/etc/agentidp/egress-ca/ca.crt"))
	})

	It("meters the vendor's traffic: requests and bytes, from the egress gateway", func() {
		since := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", system, "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-F", " ", "-c",
				fmt.Sprintf(`SELECT meter, SUM(value) FROM usage_events WHERE agent = 'ma-%s-%s' AND source = 'egress' AND ts >= '%s' GROUP BY meter ORDER BY meter;`,
					ns, agent, since)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(MatchRegexp(`(?m)^vendor_bytes [1-9]\d*`), out)
			g.Expect(out).To(MatchRegexp(`(?m)^vendor_requests [1-9]\d*`), out)
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})

	It("runs every vendor-tier catalog class on the vendor, its tool called from the sandbox", func() {
		// The mock vendor serves Anthropic's Managed Agents API too: the anthropicmanaged class's
		// agent calls its echo tool, a custom tool the harness runs against the bound MCP server.
		// It serves Devin's API: the devin class, which takes no tools, answers with Devin's echo.
		const classes = "e2e-m51-classes"
		m31Setup(classes)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", classes, "--ignore-not-found", "--wait=false"))
		})
		DeferCleanup(func() { m31DumpOnFailure(classes) }) // runs first: cleanups run last-in first-out
		applyManifestM15(fmt.Sprintf("apiVersion: v1\nkind: Secret\nmetadata: {name: vendor-key, namespace: %s}\nstringData: {api-key: %s}\n",
			classes, vendorKey))
		models := map[string]string{"anthropic": "claude-mock", "devin": "fast"}
		vendorClasses := harnessCatalog("vendor")
		Expect(vendorClasses).NotTo(BeEmpty())
		for _, c := range vendorClasses {
			By(c.Type)
			name := "vendor-" + c.Class
			Expect(c.Capabilities.VendorModels).NotTo(BeEmpty(), c.Class)
			vendor := c.Capabilities.VendorModels[0]
			model := fmt.Sprintf("  model:\n    backend: Vendor\n    model: %s\n    vendor: {name: %s, credentialSecretRef: {name: vendor-key, key: api-key}}",
				models[vendor], vendor)
			if c.Tools == "none" {
				applyManifestM15(m51AgentWithoutTools(classes, name, c.Type, model))
				m51AskVendor(classes, name, 10*time.Minute)
				continue
			}
			applyManifestM15(m31AgentWithToolOn(classes, name, "    type: "+c.Type, c.Tools, model))
			m31Ask(classes, name, "mock-"+c.Tools+"-echo", 10*time.Minute)
		}
	})

	It("does not intercept a host that is not the vendor's", func() {
		// The CA cannot vouch for another host, and the gateway does not try: the tunnel to a
		// host outside the allowlist is refused before any TLS.
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "exec", agent+"-sandbox", "-c", "harness", "--", "python3", "-c",
			`import urllib.request
try:
    urllib.request.urlopen("https://example.com/", timeout=10)
    print("REACHED")
except Exception as e:
    print("REFUSED", e)`))
		Expect(out).To(ContainSubstring("REFUSED"))
		Expect(out).To(ContainSubstring("403"), "the gateway refused the tunnel")
	})
})

// m51AgentWithoutTools is a vendor-hosted agent of a class that takes no tools.
func m51AgentWithoutTools(namespace, name, harnessType, modelBlock string) string {
	return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  harness: {type: %[3]s}
%[4]s
  sandbox: {enabled: true}
`, name, namespace, harnessType, modelBlock)
}

// m51AskVendor sends one message through the gateway until the reply is the mock vendor's echo
// of it, within within.
func m51AskVendor(namespace, agent string, within time.Duration) {
	waitForGatewayEndpointM15(namespace, agent, m31GatewayEndpoint)
	Eventually(func(g Gomega) {
		status, out := gatewayRPC(m31GatewayEndpoint, namespace, agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":`+
			`{"kind":"message","role":"user","messageId":"m-%d","parts":[{"kind":"text","text":"hello vendor class"}]}}}`, time.Now().UnixNano()), false)
		g.Expect(status).To(Equal(200), out)
		g.Expect(out).To(MatchRegexp(`mockllm-echo: (?s:.*)hello vendor class`), "the vendor (which refuses any other key) answered")
	}, within, 10*time.Second).Should(Succeed())
}

// selfSignedServerCert is a certificate for host that is its own root, for a test double.
func selfSignedServerCert(host string) (certPEM, keyPEM string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}
