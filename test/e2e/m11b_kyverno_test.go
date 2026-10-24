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

// M11b: the chart's Kyverno baseline (charts/agent-idp/templates/kyverno/policies.yaml), as
// Kyverno's CEL policy kinds. A Workspace gets the generated default-deny NetworkPolicy, and in
// the dev lane's Audit mode each validation reports what it finds in the namespace's
// PolicyReport: a privileged, token-mounting pod fails both Workspace policies, a sandbox-labelled
// pod without a RuntimeClass fails the sandbox one, and a compliant pod passes.
var _ = Describe("M11b: Kyverno baseline (default-deny generated for a Workspace; the pod validations report in Audit)", Ordered, func() {
	const testNamespace = "e2e-m11b"

	// pod is a sleeping busybox: labels and automount as given, privileged when asked.
	pod := func(name, labels string, automount, privileged bool) string {
		return fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s, labels: {%s}}
spec:
  automountServiceAccountToken: %t
  containers:
  - {name: main, image: "busybox:1.36", command: ["sleep", "3600"], securityContext: {privileged: %t}}
`, name, testNamespace, labels, automount, privileged)
	}
	// results is what the namespace's PolicyReports say about pod name, by policy.
	results := func(g Gomega, name string) map[string]string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "policyreports.wgpolicyk8s.io", "-o", "json"))
		g.Expect(err).NotTo(HaveOccurred())
		var reports struct {
			Items []struct {
				Scope   struct{ Name string } `json:"scope"`
				Results []struct {
					Policy string `json:"policy"`
					Result string `json:"result"`
				} `json:"results"`
			} `json:"items"`
		}
		g.Expect(json.Unmarshal([]byte(out), &reports)).To(Succeed())
		got := map[string]string{}
		for _, r := range reports.Items {
			if r.Scope.Name != name {
				continue
			}
			for _, res := range r.Results {
				got[res.Policy] = res.Result
			}
		}
		return got
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "validatingpolicy", "agentidp-require-no-automount-workspace")); err != nil {
			Skip("the chart's Kyverno baseline is not installed (kyverno.enabled): " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "networkpolicies,policyreports.wgpolicyk8s.io,pods", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "namespace:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "get", "generatingpolicies,validatingpolicies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "policies:\n%s\n", out)
		}
	})

	It("generates the default-deny NetworkPolicy into the Workspace's namespace", func() {
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "networkpolicy", "agentidp-default-deny",
				"-o", "jsonpath={.spec.podSelector}|{.spec.policyTypes}"))
			return strings.TrimSpace(out)
		}, 2*time.Minute, 5*time.Second).Should(Equal(`{}|["Ingress","Egress"]`))
	})

	It("reports a privileged, token-mounting pod and a sandbox pod without a RuntimeClass, and passes a compliant pod", func() {
		applyManifestM15(pod("m11b-privileged", "", true, true)) // Audit: admitted, and reported
		applyManifestM15(pod("m11b-sandbox", "agents.x-k8s.io/created-by: m11b", false, false))
		applyManifestM15(pod("m11b-compliant", "", false, false))

		Eventually(func(g Gomega) {
			g.Expect(results(g, "m11b-privileged")).To(And(
				HaveKeyWithValue("agentidp-disallow-privileged-workspace", "fail"),
				HaveKeyWithValue("agentidp-require-no-automount-workspace", "fail")))
			g.Expect(results(g, "m11b-sandbox")).To(HaveKeyWithValue("agentidp-require-runtimeclass-sandbox-pods", "fail"))
			g.Expect(results(g, "m11b-compliant")).To(And(
				HaveKeyWithValue("agentidp-disallow-privileged-workspace", "pass"),
				HaveKeyWithValue("agentidp-require-no-automount-workspace", "pass")))
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
	})
})
