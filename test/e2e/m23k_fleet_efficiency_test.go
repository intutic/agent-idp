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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

// M23k: a member's efficiency reports on the hub. The spec turns the feature on at the US spoke for
// its own duration. An OCM member copies all its reports, the one on itself (its PlatformInventory)
// included, so that lane needs no agent. A Karmada member cannot write to its hub: what it says of a
// placed agent travels in that agent's status.
var _ = Describe("M23k: member efficiency reports (a member's findings reach the hub)", Ordered, func() {
	const (
		spokeUS = "agentidp-spoke-us"
		report  = "platforminventory-cluster"
		ns      = "e2e-m23k"
	)
	spoke := func(args ...string) {
		GinkgoHelper()
		kubeconfig, prefix := os.Getenv("FLEET_KUBECONFIG"), os.Getenv("FLEET_CONTEXT_PREFIX")
		if kubeconfig == "" {
			kubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
		}
		if prefix == "" {
			prefix = "kind-"
		}
		_, err := utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "--context", prefix + spokeUS,
			"-n", "agentidp-system"}, args...)...))
		Expect(err).NotTo(HaveOccurred())
	}
	set := func(env ...string) {
		GinkgoHelper()
		spoke(append([]string{"set", "env", "deployment/agentidp-controller-manager", "-c", "manager"}, env...)...)
		spoke("rollout", "status", "deployment/agentidp-controller-manager", "--timeout=180s")
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS)); err != nil {
			Skip("fleet lane not bootstrapped (no FleetCluster " + spokeUS + ")")
		}
		requireSpokesAvailable(spokeUS)
		DeferCleanup(func() {
			set("EFFICIENCY_ENABLED-", "EFFICIENCY_INTERVAL-")
			_, _ = utils.Run(exec.Command("kubectl", "-n", spokeUS, "delete", "efficiencyreports", "--all"))
		})
		set("EFFICIENCY_ENABLED=true", "EFFICIENCY_INTERVAL=30s")
	})

	It("copies the spoke's report, under the spoke's name and without its clocks, and brings it back when it is deleted", func() {
		if fleetBackend() != "ocm" {
			Skip("OCM lane only")
		}
		copied := func(g Gomega) platformv1beta1.EfficiencyReport {
			var r platformv1beta1.EfficiencyReport
			out, err := utils.Run(exec.Command("kubectl", "-n", spokeUS, "get", "efficiencyreport", report, "-o", "json"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(json.Unmarshal([]byte(out), &r)).To(Succeed())
			g.Expect(r.Spec).To(Equal(platformv1beta1.EfficiencyReportSpec{Cluster: spokeUS,
				TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "PlatformInventory", Name: "cluster"}}))
			g.Expect(r.Status.Conditions).To(ContainElement(HaveField("Type", platformv1beta1.ConditionEvaluated)))
			g.Expect(r.Status.Candidates).To(BeEmpty())
			return r
		}
		var first platformv1beta1.EfficiencyReport
		Eventually(func(g Gomega) { first = copied(g) }, 3*time.Minute, 5*time.Second).Should(Succeed())

		_, err := utils.Run(exec.Command("kubectl", "-n", spokeUS, "delete", "efficiencyreport", report))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) { g.Expect(copied(g).UID).NotTo(Equal(first.UID)) }, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("keeps what a Karmada member says of a placed agent beside that agent, and removes it with the agent", func() {
		if fleetBackend() != "karmada" {
			Skip("Karmada lane only")
		}
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "--all", "--timeout=180s"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", ns, "--ignore-not-found"))
		})
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: e2e-m23k}
spec: {residency: us}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: judged, namespace: e2e-m23k}
spec:
  tenantRef: e2e-m23k
  harness: {type: Custom, image: "ghcr.io/intutic/harness-echo:dev", systemMessage: "You are judged."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  sandbox: {enabled: true}
  placement: {numberOfClusters: 1}
`)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())

		name := "managedagent-judged." + spokeUS
		Eventually(func(g Gomega) {
			var r platformv1beta1.EfficiencyReport
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "efficiencyreport", name, "-o", "json"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(json.Unmarshal([]byte(out), &r)).To(Succeed())
			g.Expect(r.Spec).To(Equal(platformv1beta1.EfficiencyReportSpec{Cluster: spokeUS,
				TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ns, Name: "judged"}}))
			g.Expect(r.Status.Conditions).To(ContainElement(HaveField("Type", platformv1beta1.ConditionEvaluated)))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "judged", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "efficiencyreports", "-o", "name"))
			return strings.TrimSpace(out)
		}, time.Minute, 2*time.Second).ShouldNot(ContainSubstring(name))
	})
})
