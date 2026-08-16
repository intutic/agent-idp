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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ishangupta-ds/agent-idp/test/utils"
)

// M11's scenario: this chart's NetworkPolicy baseline (charts/agent-idp/templates/
// networkpolicy/*.yaml) is actually enforced by the cluster's CNI, not just applied and
// silently ignored — the plan's own words for this: "test 0 is an enforcement probe so a
// non-enforcing CNI fails loudly." A cluster running a CNI that doesn't implement
// NetworkPolicy (e.g. plain kindnet, unlike this project's Cilium) would let every
// connection below through, and THIS test would be the one that fails, rather than every
// other security-relevant e2e scenario silently "passing" for the wrong reason.
//
// Also covers a chaos drill (the plan's "kill operator ... stuck-finalizer drill" line):
// the operator Deployment must self-heal after its pod is killed, and reconciliation must
// resume correctly afterward, not get stuck.
//
// Assumes hack/kind/bootstrap.sh already deployed charts/agent-idp with
// dev-values.yaml (networkPolicy.enabled: true) — see that chart's README for the exact
// pinhole set these assertions are checking.
var _ = Describe("M11: hardening (NetworkPolicy enforcement probe + chaos drill)", Ordered, func() {
	const (
		testNamespace = "e2e-m11"
		agentidpNS    = "agentidp-system"
		probeTimeout  = 5 * time.Second
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	// curlFrom runs a short-lived curl pod in testNamespace against target, returning
	// (succeeded, output). A connection that never completes within probeTimeout counts as
	// failure — curl's own -m flag enforces this rather than relying on kubectl's pod
	// timeout, which would otherwise take much longer to notice a silently-dropped
	// connection (NetworkPolicy denial is a silent packet drop, not a fast RST).
	curlFrom := func(name, target string) (bool, string) {
		script := fmt.Sprintf("curl -sS -o /dev/null -w '%%{http_code}' -m %d %s || echo CURL_FAILED",
			int(probeTimeout.Seconds()), target)
		out, err := utils.Run(exec.Command("kubectl", "run", name, "-n", testNamespace,
			"--image=curlimages/curl:latest", "--restart=Never", "--rm", "-i", "--command",
			"--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred(), "kubectl run itself should succeed even if curl fails inside it")
		return !strings.Contains(out, "CURL_FAILED"), out
	}

	It("blocks cross-namespace access to litellm-postgres (no pinhole grants this)", func() {
		succeeded, out := curlFrom("e2e-m11-probe-deny",
			fmt.Sprintf("http://litellm-postgres.%s.svc.cluster.local:5432", agentidpNS))
		Expect(succeeded).To(BeFalse(),
			"litellm-postgres must NOT be reachable cross-namespace — if this succeeds, either "+
				"the NetworkPolicy baseline isn't applied or the CNI isn't enforcing it. Output: %s",
			out)
	})

	It("allows cross-namespace access to litellm on port 4000 (the one explicit pinhole)", func() {
		Eventually(func(g Gomega) {
			succeeded, out := curlFrom("e2e-m11-probe-allow",
				fmt.Sprintf("http://litellm.%s.svc.cluster.local:4000/health/liveliness", agentidpNS))
			g.Expect(succeeded).To(BeTrue(), "litellm's cross-namespace ingress pinhole should allow this. Output: %s", out)
		}, 30*time.Second, 5*time.Second).Should(Succeed())
	})

	It("recovers after the operator pod is killed mid-flight", func() {
		By("confirming the operator is up before the drill")
		_, err := utils.Run(exec.Command("kubectl", "-n", agentidpNS, "rollout", "status",
			"deployment/agentidp-controller-manager", "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())

		By("killing the operator pod")
		_, err = utils.Run(exec.Command("kubectl", "-n", agentidpNS, "delete", "pod",
			"-l", "control-plane=controller-manager"))
		Expect(err).NotTo(HaveOccurred())

		By("confirming the Deployment self-heals")
		_, err = utils.Run(exec.Command("kubectl", "-n", agentidpNS, "rollout", "status",
			"deployment/agentidp-controller-manager", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		By("confirming reconciliation resumes: a Tenant created right after the kill still syncs")
		tenantName := "e2e-m11-chaos-tenant"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1alpha1
kind: Tenant
metadata:
  name: %s
spec:
  quotas:
    maxUSDPerDay: "10"
`, tenantName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		})

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "tenant", tenantName,
				"-o", `jsonpath={.status.conditions[?(@.type=="LiteLLMTeamReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"), "reconciliation must resume after the operator pod is killed, not stay stuck")
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})
})
