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

// M28b: the platform API over gRPC. The same service the JSON API serves is a gRPC service on
// the same port (connect-go: gRPC, gRPC-Web and Connect), discoverable by server reflection,
// behind the same TokenReview and impersonation — so a stock grpcurl, holding a
// ServiceAccount token, sees exactly what its RBAC allows, an approver's decision is
// attributed to it, and WatchApprovals streams the inbox and its changes as they happen.
var _ = Describe("M28b: platform API over gRPC (reflection; RBAC-scoped like the JSON API; Unauthenticated without a token; decisions attributed; WatchApprovals streams changes)", Ordered, func() {
	const (
		nsA        = "e2e-m28b-a"
		nsB        = "e2e-m28b-b"
		systemNS   = "agentidp-system"
		target     = "agentidp-api." + systemNS + ".svc.cluster.local:8091"
		service    = "agentidp.platform.v1.PlatformService"
		grpcPod    = "e2e-m28b-grpcurl"
		viewerSA   = "m28b-viewer"
		approverSA = "m28b-approver"
	)
	tokens := map[string]string{}

	// grpcurl runs one call in the probe pod; token "" sends no authorization.
	grpcurl := func(token, method, body string) (string, error) {
		args := []string{"-n", nsA, "exec", grpcPod, "--", "grpcurl", "-insecure", "-max-time", "20"}
		if token != "" {
			args = append(args, "-H", "authorization: Bearer "+token)
		}
		if body != "" {
			args = append(args, "-d", body)
		}
		args = append(args, target, service+"/"+method)
		return utils.Run(exec.Command("kubectl", args...))
	}
	call := func(token, method, body string) map[string]any {
		out, err := grpcurl(token, method, body)
		Expect(err).NotTo(HaveOccurred(), "%s: %s", method, out)
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed(), out)
		return parsed
	}

	BeforeAll(func() {
		for _, ns := range []string{nsA, nsB} {
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
			Expect(err).NotTo(HaveOccurred())
			applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m28b-key, namespace: %[1]s}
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
    apiKeySecret: m28b-key
`, ns))
		}
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[2]s, namespace: %[1]s}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[3]s, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m28b-viewer, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-viewer}
subjects:
- {kind: ServiceAccount, name: %[2]s, namespace: %[1]s}
- {kind: ServiceAccount, name: %[3]s, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: m28b-approver, namespace: %[1]s}
rules:
- apiGroups: [platform.agentidp.io]
  resources: [approvalrequests/status]
  verbs: [update, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m28b-approver, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: m28b-approver}
subjects:
- {kind: ServiceAccount, name: %[3]s, namespace: %[1]s}
---
apiVersion: v1
kind: Pod
metadata:
  name: %[4]s
  namespace: %[1]s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - name: grpcurl
    image: fullstorydev/grpcurl:v1.9.3-alpine
    command: ["sleep", "1800"]
`, nsA, viewerSA, approverSA, grpcPod))
		_, err := utils.Run(exec.Command("kubectl", "-n", nsA, "wait", "--for=condition=Ready", "pod/"+grpcPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		for _, sa := range []string{viewerSA, approverSA} {
			out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "create", "token", sa, "--duration=1h"))
			Expect(err).NotTo(HaveOccurred())
			tokens[sa] = strings.TrimSpace(out)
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

	It("is discoverable by reflection and answers Unauthenticated without a token", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", grpcPod, "--", "grpcurl", "-insecure", "-max-time", "10", target, "list"))
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(ContainSubstring(service))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
		out, err := grpcurl("", "GetMe", "")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("Unauthenticated"))
		me := call(tokens[viewerSA], "GetMe", "")
		Expect(me["username"]).To(Equal("system:serviceaccount:" + nsA + ":" + viewerSA))
	})

	It("scopes agents to the caller's RBAC, as the JSON API does", func() {
		agents := call(tokens[viewerSA], "ListAgents", "")["agents"].([]any)
		Expect(agents).To(HaveLen(1))
		Expect(agents[0].(map[string]any)["namespace"]).To(Equal(nsA))
		out, err := grpcurl(tokens[viewerSA], "GetAgent", fmt.Sprintf(`{"namespace":%q,"name":%q}`, nsB, "agent-"+nsB))
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("PermissionDenied"))
	})

	It("streams the inbox and a decision made while watching, attributed to the approver", func() {
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: m28b-gate, namespace: %[1]s}
spec:
  match: {riskClasses: ["m28b"]}
  minApprovals: 1
  ttlSeconds: 600
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalRequest
metadata: {name: m28b-request, namespace: %[1]s}
spec:
  policyRef: m28b-gate
  agentRef: agent-%[1]s
  subject: {kind: ToolCall, tool: deploy, riskClasses: ["m28b"], summary: "deploy to prod"}
  expiresAt: "%[2]s"
`, nsA, time.Now().Add(30*time.Minute).UTC().Format(time.RFC3339)))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", nsA, "get", "approvalrequest", "m28b-request", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Pending"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		By("the viewer watches the namespace's inbox in the background")
		_, err := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", grpcPod, "--", "sh", "-c", fmt.Sprintf(
			`grpcurl -insecure -max-time 40 -H 'authorization: Bearer %s' -d '{"namespace":%q}' %s %s/WatchApprovals > /tmp/watch 2>&1 &`,
			tokens[viewerSA], nsA, target, service)))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", grpcPod, "--", "cat", "/tmp/watch"))
			g.Expect(out).To(ContainSubstring("TYPE_ADDED"))
			g.Expect(out).To(ContainSubstring("m28b-request"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("a viewer may not decide; the approver's decision is theirs")
		out, err := grpcurl(tokens[viewerSA], "DecideApproval", fmt.Sprintf(`{"namespace":%q,"name":"m28b-request","verdict":"Approve"}`, nsA))
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("PermissionDenied"))
		decided := call(tokens[approverSA], "DecideApproval", fmt.Sprintf(`{"namespace":%q,"name":"m28b-request","verdict":"Approve","comment":"via grpc"}`, nsA))
		approver := "system:serviceaccount:" + nsA + ":" + approverSA
		Expect(decided["decisions"].([]any)[0].(map[string]any)["by"]).To(Equal(approver))

		By("the watch saw the decision and the policy's verdict as they happened")
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", nsA, "exec", grpcPod, "--", "cat", "/tmp/watch"))
			g.Expect(out).To(ContainSubstring("TYPE_MODIFIED"))
			g.Expect(out).To(ContainSubstring(approver))
			g.Expect(out).To(ContainSubstring(`"phase": "Approved"`))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})
})
