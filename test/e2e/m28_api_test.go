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

// M28 (row 5): the platform API and console. The API authenticates a bearer token with a
// TokenReview and impersonates the caller for every read and write, so a ServiceAccount bound
// to agentidp-viewer in one namespace sees exactly that namespace's agents through the API,
// a token with no roles sees nothing, no token is a 401, an approver's decision is recorded
// under the ServiceAccount's own name, the usage the API reports equals the metering store's
// sums, and the console is served from the same binary.
var _ = Describe("M28: platform API + console (TokenReview + impersonation: RBAC-scoped listing, 401/403, decisions attributed to the caller, usage equal to the store; console served)", Ordered, func() {
	const (
		nsA        = "e2e-m28-a"
		nsB        = "e2e-m28-b"
		systemNS   = "agentidp-system"
		apiURL     = "https://agentidp-api." + systemNS + ".svc.cluster.local:8091"
		curlPod    = "e2e-m28-curl"
		viewerSA   = "m28-viewer"
		approverSA = "m28-approver"
		nobodySA   = "m28-nobody"
	)
	var tokens = map[string]string{}

	curl := func(args ...string) string {
		full := append([]string{"-n", nsA, "exec", curlPod, "--", "curl", "-sS", "-k", "-m", "20"}, args...)
		out, err := utils.Run(exec.Command("kubectl", full...))
		Expect(err).NotTo(HaveOccurred(), "curl %v: %s", args, out)
		return out
	}
	apiGet := func(token, path string) (int, map[string]any) {
		args := []string{"-o", "/tmp/body", "-w", "%{http_code}", apiURL + path}
		if token != "" {
			args = append([]string{"-H", "Authorization: Bearer " + token}, args...)
		}
		code := strings.TrimSpace(curl(args...))
		body, _ := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", curlPod, "--", "cat", "/tmp/body"))
		var parsed map[string]any
		_ = json.Unmarshal([]byte(body), &parsed)
		var status int
		_, _ = fmt.Sscanf(code, "%d", &status)
		return status, parsed
	}
	apiPost := func(token, path, body string) (int, map[string]any) {
		code := strings.TrimSpace(curl("-H", "Authorization: Bearer "+token, "-H", "Content-Type: application/json",
			"-X", "POST", "-d", body, "-o", "/tmp/body", "-w", "%{http_code}", apiURL+path))
		out, _ := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", curlPod, "--", "cat", "/tmp/body"))
		var parsed map[string]any
		_ = json.Unmarshal([]byte(out), &parsed)
		var status int
		_, _ = fmt.Sscanf(code, "%d", &status)
		return status, parsed
	}
	token := func(sa string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "create", "token", sa, "--duration=1h"))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		for _, ns := range []string{nsA, nsB} {
			// A rerun can start while the previous run's namespace is still terminating.
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
			Expect(err).NotTo(HaveOccurred())
		}
		By("an agent in each namespace (no model traffic needed: the API reads objects and the store)")
		for _, ns := range []string{nsA, nsB} {
			applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m28-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: agent-%[1]s
  namespace: %[1]s
spec:
  harness:
    type: Declarative
    systemMessage: "Answer in one word."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: m28-key
`, ns))
		}
		By("three ServiceAccounts in namespace A: a viewer of A, an approver in A, and one with no roles")
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[2]s, namespace: %[1]s}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[3]s, namespace: %[1]s}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[4]s, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m28-viewer, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-viewer}
subjects:
- {kind: ServiceAccount, name: %[2]s, namespace: %[1]s}
- {kind: ServiceAccount, name: %[3]s, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: m28-approver, namespace: %[1]s}
rules:
- apiGroups: [platform.agentidp.io]
  resources: [approvalrequests/status]
  verbs: [update, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m28-approver, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: m28-approver}
subjects:
- {kind: ServiceAccount, name: %[3]s, namespace: %[1]s}
---
apiVersion: v1
kind: Pod
metadata:
  name: %[5]s
  namespace: %[1]s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.11.1
    command: ["sleep", "1800"]
`, nsA, viewerSA, approverSA, nobodySA, curlPod))
		_, err := utils.Run(exec.Command("kubectl", "-n", nsA, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		for _, sa := range []string{viewerSA, approverSA, nobodySA} {
			tokens[sa] = token(sa)
		}
	})

	AfterAll(func() {
		for _, ns := range []string{nsA, nsB} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", systemNS, "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator log tail:\n%s\n", out)
		}
	})

	It("answers 401 without a token and 200 with the caller's identity", func() {
		Eventually(func(g Gomega) {
			status, body := apiGet("", "/api/v1/me")
			g.Expect(status).To(Equal(401), "%v", body)
		}, 90*time.Second, 3*time.Second).Should(Succeed())
		status, body := apiGet(tokens[viewerSA], "/api/v1/me")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["username"]).To(Equal("system:serviceaccount:" + nsA + ":" + viewerSA))
	})

	It("scopes the agent list to the caller's RBAC: A's viewer sees A only, B's agent is a 403, no roles sees nothing", func() {
		status, body := apiGet(tokens[viewerSA], "/api/v1/agents")
		Expect(status).To(Equal(200), "%v", body)
		agents := body["agents"].([]any)
		Expect(agents).To(HaveLen(1))
		Expect(agents[0].(map[string]any)["namespace"]).To(Equal(nsA))

		status, body = apiGet(tokens[viewerSA], "/api/v1/agents/"+nsB+"/agent-"+nsB)
		Expect(status).To(Equal(403), "%v", body)

		status, body = apiGet(tokens[nobodySA], "/api/v1/agents")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["agents"]).To(BeEmpty())

		status, body = apiGet(tokens[viewerSA], "/api/v1/namespaces")
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["namespaces"]).To(ConsistOf(nsA))
	})

	It("reports the same usage the metering store sums for the agent", func() {
		alias := "ma-" + nsA + "-agent-" + nsA
		_, err := utils.Run(exec.Command("kubectl", "-n", systemNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-v", "ON_ERROR_STOP=1", "-Atc", fmt.Sprintf(`
INSERT INTO usage_events (idempotency_key, ts, tenant, agent, session, meter, value, source) VALUES
 ('m28-1', now() - interval '5 minutes', 'e2e', '%[1]s', '', 'tokens_in', 120, 'litellm'),
 ('m28-2', now() - interval '5 minutes', 'e2e', '%[1]s', '', 'tokens_out', 30, 'litellm'),
 ('m28-3', now() - interval '5 minutes', 'e2e', '%[1]s', '', 'usd_cost', 0.0125, 'litellm'),
 ('m28-4', now() - interval '3 days', 'e2e', '%[1]s', '', 'usd_cost', 0.5, 'litellm')
ON CONFLICT DO NOTHING;`, alias)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", systemNS, "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-Atc", fmt.Sprintf(`DELETE FROM usage_events WHERE agent = '%s'`, alias)))
		})
		status, body := apiGet(tokens[viewerSA], "/api/v1/agents/"+nsA+"/agent-"+nsA)
		Expect(status).To(Equal(200), "%v", body)
		day := body["usage24h"].(map[string]any)
		month := body["usage30d"].(map[string]any)
		Expect(day["tokensIn"]).To(BeNumerically("==", 120))
		Expect(day["tokensOut"]).To(BeNumerically("==", 30))
		Expect(day["usdCost"]).To(BeNumerically("~", 0.0125, 1e-9))
		Expect(month["usdCost"]).To(BeNumerically("~", 0.5125, 1e-9))
	})

	It("records an approval decision under the approver ServiceAccount and refuses a viewer's", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: m28-gate, namespace: %[1]s}
spec:
  match: {riskClasses: ["m28"]}
  minApprovals: 1
  ttlSeconds: 600
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalRequest
metadata: {name: m28-request, namespace: %[1]s}
spec:
  policyRef: m28-gate
  agentRef: agent-%[1]s
  subject: {kind: ToolCall, tool: deploy, riskClasses: ["m28"], summary: "deploy to prod"}
  expiresAt: "%[2]s"
`, nsA, time.Now().Add(30*time.Minute).UTC().Format(time.RFC3339)))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "get", "approvalrequest", "m28-request", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Pending"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		status, body := apiGet(tokens[viewerSA], "/api/v1/approvals?namespace="+nsA)
		Expect(status).To(Equal(200), "%v", body)
		Expect(body["approvals"].([]any)).To(HaveLen(1))

		status, body = apiPost(tokens[viewerSA], "/api/v1/approvals/"+nsA+"/m28-request/decision", `{"verdict":"Approve"}`)
		Expect(status).To(Equal(403), "a viewer must not decide: %v", body)

		status, body = apiPost(tokens[approverSA], "/api/v1/approvals/"+nsA+"/m28-request/decision", `{"verdict":"Approve","comment":"via the console","by":"forged"}`)
		Expect(status).To(Equal(200), "%v", body)
		out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "get", "approvalrequest", "m28-request", "-o", "jsonpath={.status.decisions[0].by}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("system:serviceaccount:" + nsA + ":" + approverSA))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "get", "approvalrequest", "m28-request", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Approved"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	It("serves the console from the operator binary", func() {
		out := curl("-o", "/dev/null", "-w", "%{http_code} %{content_type}", apiURL+"/console/")
		Expect(out).To(HavePrefix("200 text/html"))
		page := curl(apiURL + "/console/")
		Expect(page).To(ContainSubstring("Agent-IDP"))
	})
})
