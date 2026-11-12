//go:build e2e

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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M23h: placement by sandbox class. A FleetCluster asserts the SandboxClasses its cluster runs; an
// agent naming a class is placed only where it is asserted, and on an OCM member the cluster's own
// claim of its Ready classes is compared with the record. On the fleet lane with the Substrate
// spoke (SUBSTRATE_SPOKES=agentidp-spoke-eu), the placed agent runs in the class's own pool there.
var _ = Describe("M23h: placement by sandbox class (FleetCluster.spec.sandboxClasses; the spoke's Ready classes claimed and compared)", Ordered, func() {
	const (
		testNamespace = "e2e-m23h"
		tenantName    = "e2e-m23h-tenant"
		agentName     = "class-agent"
		class         = "substrate-gvisor"
		spokeEU       = "agentidp-spoke-eu"
		spokeUS       = "agentidp-spoke-us"
	)
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	contextPrefix := os.Getenv("FLEET_CONTEXT_PREFIX")
	if contextPrefix == "" {
		contextPrefix = "kind-"
	}
	spoke := func(cluster string, args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", fleetKubeconfig, "--context", contextPrefix + cluster}, args...)...))
	}
	assert := func(cluster string, classes string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", "patch", "fleetcluster", cluster, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"sandboxClasses":%s}}`, classes)))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		requireSpokesAvailable(spokeEU, spokeUS)
		if out, err := spoke(spokeEU, "get", "crd", "agenttemplates.api.kagent.dev", "-o", "name"); err != nil || strings.TrimSpace(out) == "" {
			Skip("the EU spoke runs no kagent 1.0 (bootstrap the fleet with SUBSTRATE_SPOKES=" + spokeEU + ")")
		}
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %s}
spec: {}
`, tenantName))
		assert(spokeEU, `["`+class+`"]`)
		assert(spokeUS, `null`)
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		for _, c := range []string{spokeEU, spokeUS} {
			_, _ = utils.Run(exec.Command("kubectl", "patch", "fleetcluster", c, "--type=merge", "-p", `{"spec":{"sandboxClasses":null}}`))
			_, _ = spoke(c, "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false")
			_, _ = spoke(c, "delete", "tenant", tenantName, "--ignore-not-found")
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "get", "fleetclusters", "-o", "yaml"))
			agents, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "fleetclusters:\n%s\nagents:\n%s\n", out, agents)
		}
	})

	It("on OCM, records the classes a member claims Ready and the asserted ones that are not", func() {
		if fleetBackend() != "ocm" {
			Skip("a Karmada member has no channel for its classes; the record's assertion stands alone")
		}
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeEU, "-o",
				`jsonpath={.status.reported.sandboxClasses}|{.status.conditions[?(@.type=="Consistent")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(class))
			g.Expect(out).To(HaveSuffix("|True"))
		}, 4*time.Minute, 10*time.Second).Should(Succeed())

		// A class asserted and not Ready there is recorded; it does not make the cluster disagree.
		assert(spokeUS, `["e2e-m23h-absent"]`)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS, "-o",
				`jsonpath={.status.reported.sandboxClassesNotReady}|{.status.conditions[?(@.type=="Consistent")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("e2e-m23h-absent"))
			g.Expect(out).To(HaveSuffix("|True"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		assert(spokeUS, `null`)
	})

	It("places an agent naming a class only where the class is asserted, and runs it in the class's pool there", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata: {name: team, namespace: %[1]s}
spec: {tenantRef: %[2]s}
---
apiVersion: v1
kind: Secret
metadata: {name: model-key, namespace: %[1]s}
stringData: {api-key: sk-dummy-not-used}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini, apiKeySecret: model-key}
  sandbox: {className: %[4]s}
  placement: {numberOfClusters: 2}
`, testNamespace, tenantName, agentName, class))

		By("placed on the EU spoke only; the others are excluded for the class")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[*].cluster}|{.status.conditions[?(@.type=="Placed")].message}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HavePrefix(spokeEU + "|"))
			g.Expect(out).To(ContainSubstring("not running the agent's sandbox class"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("the model key is the spoke's to provide")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "--kubeconfig", fleetKubeconfig, "--context", contextPrefix+spokeEU, "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("apiVersion: v1\nkind: Secret\nmetadata: {name: model-key, namespace: %s}\nstringData: {api-key: sk-dummy-not-used}\n", testNamespace))
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		By("the spoke runs it in the class's own pool")
		Eventually(func(g Gomega) {
			pool, err := spoke(spokeEU, "-n", testNamespace, "get", "workerpool.ate.dev", "kagent-default-"+class, "-o", "jsonpath={.status.readyReplicas}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pool).To(Equal("1"))
			out, err := spoke(spokeEU, "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="HarnessReady")].reason}`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("AgentReady"))
		}, 6*time.Minute, 10*time.Second).Should(Succeed())

		By("dropping the class from the EU record withdraws the agent")
		assert(spokeEU, `null`)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[*].cluster}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
