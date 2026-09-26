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

// M28c: console sign-in with OIDC. The dev chart ships Dex, served under /dex on the platform
// API's own origin, with local dev accounts (alice and bob are agentidp-viewer, carol has no
// roles). The API verifies Dex's ID tokens itself and impersonates oidc:<email>, so RBAC bound
// to that name decides: alice sees the agents, carol sees none, alice may not decide an
// approval, and bob — given the approver Role here — decides one under his OIDC name. Tokens
// are minted headlessly with Dex's password grant through the API's /dex proxy; the browser
// Authorization Code + PKCE flow is the same token, checked by hand.
var _ = Describe("M28c: console sign-in with OIDC (bundled Dex behind the API; ID tokens verified by the API and impersonated as oidc:<email>)", Ordered, func() {
	const (
		ns       = "e2e-m28c"
		systemNS = "agentidp-system"
		apiURL   = "https://agentidp-api." + systemNS + ".svc.cluster.local:8091"
		curlPod  = "e2e-m28c-curl"
	)
	curl := func(args ...string) string {
		out, err := utils.Run(exec.Command("kubectl", append([]string{"-n", ns, "exec", curlPod, "--", "curl", "-sS", "-k", "-m", "20"}, args...)...))
		Expect(err).NotTo(HaveOccurred(), "curl %v: %s", args, out)
		return out
	}
	// request calls the API with token and returns the status and the decoded body.
	request := func(token, method, path, body string) (int, map[string]any) {
		args := []string{"-X", method, "-o", "/tmp/body", "-w", "%{http_code}", "-H", "Authorization: Bearer " + token}
		if body != "" {
			args = append(args, "-H", "Content-Type: application/json", "-d", body)
		}
		code := strings.TrimSpace(curl(append(args, apiURL+path)...))
		raw, _ := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPod, "--", "cat", "/tmp/body"))
		var parsed map[string]any
		_ = json.Unmarshal([]byte(raw), &parsed)
		var status int
		_, _ = fmt.Sscanf(code, "%d", &status)
		return status, parsed
	}
	signIn := func(user string) string {
		out := curl(apiURL+"/dex/token", "-d", "grant_type=password", "-d", "client_id=agentidp-console",
			"-d", "username="+user+"@example.com", "-d", "password="+user, "-d", "scope=openid email profile groups")
		var tokens struct {
			IDToken string `json:"id_token"`
		}
		Expect(json.Unmarshal([]byte(out), &tokens)).To(Succeed(), out)
		Expect(tokens.IDToken).NotTo(BeEmpty(), out)
		return tokens.IDToken
	}

	BeforeAll(func() {
		out, _ := utils.Run(exec.Command("kubectl", "-n", systemNS, "get", "deploy", "dex", "--ignore-not-found", "-o", "name"))
		if !strings.Contains(out, "dex") {
			Skip("no bundled Dex (chart value dex.enabled; dev-values enables it)")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m28c-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: signed-in, namespace: %[1]s}
spec:
  harness: {type: Declarative, systemMessage: "Answer in one word."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m28c-key}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: m28c-approver, namespace: %[1]s}
rules:
- apiGroups: [platform.agentidp.io]
  resources: [approvalrequests/status]
  verbs: [update, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m28c-approver, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: m28c-approver}
subjects:
- {kind: User, apiGroup: rbac.authorization.k8s.io, name: "oidc:bob@example.com"}
---
apiVersion: v1
kind: Pod
metadata:
  name: %[2]s
  namespace: %[1]s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: curlimages/curl:8.11.1, command: ["sleep", "1800"]}
`, ns, curlPod))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", systemNS, "logs", "deployment/dex", "--tail=20"))
			_, _ = fmt.Fprintf(GinkgoWriter, "dex log tail:\n%s\n", out)
		}
	})

	It("tells the console where to sign in, and serves the provider on the API's origin", func() {
		status, body := request("", "GET", "/api/v1/auth/config", "")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["clientID"]).To(Equal("agentidp-console"))
		Expect(body["issuerURL"]).To(HaveSuffix("/dex"))
		discovery := curl(apiURL + "/dex/.well-known/openid-configuration")
		Expect(discovery).To(ContainSubstring(`"authorization_endpoint"`))
		Expect(discovery).To(ContainSubstring(`"S256"`), "PKCE")
	})

	It("impersonates the signed-in user, so RBAC bound to oidc:<email> decides what they see", func() {
		alice, carol := signIn("alice"), signIn("carol")
		status, body := request(alice, "GET", "/api/v1/me", "")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["username"]).To(Equal("oidc:alice@example.com"))

		status, body = request(alice, "GET", "/api/v1/agents?namespace="+ns, "")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["agents"].([]any)).To(HaveLen(1))
		status, _ = request(carol, "GET", "/api/v1/agents?namespace="+ns, "")
		Expect(status).To(Equal(403), "carol has no roles")

		tampered := alice[:len(alice)-6] + "AAAAAA"
		status, _ = request(tampered, "GET", "/api/v1/me", "")
		Expect(status).To(Equal(401), "a token with a broken signature is refused")
	})

	It("attributes an approval decision to the OIDC identity that made it", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: m28c-gate, namespace: %[1]s}
spec:
  match: {riskClasses: ["m28c"]}
  minApprovals: 1
  ttlSeconds: 600
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalRequest
metadata: {name: m28c-request, namespace: %[1]s}
spec:
  policyRef: m28c-gate
  agentRef: signed-in
  subject: {kind: ToolCall, tool: deploy, riskClasses: ["m28c"], summary: "deploy to prod"}
  expiresAt: "%[2]s"
`, ns, time.Now().Add(30*time.Minute).UTC().Format(time.RFC3339)))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "approvalrequest", "m28c-request", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Pending"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		path := "/api/v1/approvals/" + ns + "/m28c-request/decision"
		status, body := request(signIn("alice"), "POST", path, `{"verdict":"Approve"}`)
		Expect(status).To(Equal(403), "a viewer may not decide: %v", body)
		status, body = request(signIn("bob"), "POST", path, `{"verdict":"Approve","comment":"signed in with Dex"}`)
		Expect(status).To(Equal(200), "%v", body)
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "approvalrequest", "m28c-request", "-o", "jsonpath={.status.decisions[0].by}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("oidc:bob@example.com"))
	})
})
