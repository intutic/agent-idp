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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M23c (Fleet v2 F3, F4): the hub sees a placed agent's full status, as the member cluster reports
// it. On the OCM lane the FleetCluster reconciler enables the reporter add-on on every recorded
// cluster; OCM registers it and hands the spoke a hub kubeconfig scoped to its own cluster
// namespace; the spoke's operator writes a PlacedAgentReport there. On the Karmada lane Karmada
// reflects each member copy's whole status into the agent's ResourceBinding. Either way the hub
// copies the conditions onto the agent's status.placement. A change made on the hub, reconciled on
// the spoke, comes back as a newer observedGeneration; a change made on the spoke alone (its own
// provider-jurisdiction table) comes back as a changed condition; on OCM a spoke that stops
// reporting has its conditions shown Unknown/ReportStale. Deleting the agent withdraws it.
var _ = Describe("M23c: fleet status (a member cluster reports a placed agent's full status to the hub)", Ordered, func() {
	const (
		testNamespace = "e2e-m23c"
		tenantName    = "e2e-m23c-tenant"
		agentName     = "reported-agent"
		spokeEU       = "agentidp-spoke-eu"
	)
	reportName := "ma-" + testNamespace + "-" + agentName // fleet.WorkName
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	contextPrefix := os.Getenv("FLEET_CONTEXT_PREFIX")
	if contextPrefix == "" {
		contextPrefix = "kind-"
	}
	spoke := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", fleetKubeconfig, "--context", contextPrefix + spokeEU}, args...)...))
	}
	apply := func(manifest string) error {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	agent := func(systemMessage string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  tenantRef: %s
  harness: {type: Declarative, systemMessage: %q}
  model: {backend: ExternalAPI, provider: mistral, model: mistral-small}
  placement:
    clusterSelector:
      matchLabels: {fleet.agentidp.io/region: eu-west}
`, agentName, testNamespace, tenantName, systemMessage)
	}
	// conditionSet renders type=status pairs, sorted, from a "type=status " jsonpath listing.
	conditionSet := func(out string) string {
		pairs := strings.Fields(out)
		slices.Sort(pairs)
		return strings.Join(pairs, " ")
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeEU)); err != nil {
			Skip("fleet lane has no FleetClusters (re-run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		requireSpokesAvailable(spokeEU)
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {residency: eu}\n", tenantName))).To(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		_, _ = spoke("delete", "ns", testNamespace, "--ignore-not-found", "--wait=false")
		_, _ = spoke("delete", "tenant", tenantName, "--ignore-not-found")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			hub, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o", "yaml"))
			reports, _ := utils.Run(exec.Command("kubectl", "-n", spokeEU, "get", "placedagentreports,managedclusteraddons", "-o", "yaml"))
			addon, _ := spoke("-n", "agentidp-system", "get", "configmap,secret", "-o", "name")
			logs, _ := spoke("-n", "agentidp-system", "logs", "deploy/agentidp-controller-manager", "--tail=60")
			_, _ = fmt.Fprintf(GinkgoWriter, "hub agent:\n%s\nhub reports/addon:\n%s\nspoke add-on objects:\n%s\nspoke operator:\n%s\n", hub, reports, addon, logs)
		}
	})

	It("registers the reporter add-on on the recorded spoke (OCM)", func() {
		if fleetBackend() != "ocm" {
			Skip("Karmada reflects member status itself; there is no reporter add-on")
		}
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", spokeEU, "get", "managedclusteraddon", "agentidp-fleet-reporter", "-o",
				`jsonpath={.status.conditions[?(@.type=="RegistrationApplied")].status}|{.status.registrations[0].kubeClient.subject.user}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HavePrefix("True|system:open-cluster-management:cluster:"+spokeEU+":addon:agentidp-fleet-reporter:"),
				"registered with a hub identity scoped to this cluster")
			names, err := spoke("-n", "agentidp-system", "get", "configmap/agentidp-fleet-reporter", "secret/agentidp-fleet-reporter-hub-kubeconfig", "-o", "name")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Fields(names)).To(HaveLen(2))
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("shows the spoke's own conditions on the hub agent, and follows a change made on the hub", func() {
		Expect(apply(agent("You plan."))).To(Succeed())
		if fleetBackend() == "ocm" {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", spokeEU, "get", "placedagentreport", reportName, "-o", "jsonpath={.spec.agentName}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal(agentName))
			}, 4*time.Minute, 5*time.Second).Should(Succeed())
		}

		Eventually(func(g Gomega) {
			onSpoke, err := spoke("-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={range .status.conditions[*]}{.type}={.status} {end}`)
			g.Expect(err).NotTo(HaveOccurred())
			onHub, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={range .status.placement.clusters[0].conditions[*]}{.type}={.status} {end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(conditionSet(onHub)).NotTo(BeEmpty())
			g.Expect(conditionSet(onHub)).To(Equal(conditionSet(onSpoke)), "the hub shows exactly the spoke's conditions")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		first, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
			`jsonpath={.status.placement.clusters[0].observedGeneration}|{.status.placement.clusters[0].operatorVersion}`))
		Expect(err).NotTo(HaveOccurred())
		parts := strings.Split(first, "|")
		if fleetBackend() == "ocm" {
			Expect(parts[1]).NotTo(BeEmpty(), "the spoke reports its operator version")
		}

		By("an edit on the hub travels to the spoke and comes back as a newer observedGeneration")
		Expect(apply(agent("You plan, carefully."))).To(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[0].observedGeneration}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(Equal(parts[0]))
			g.Expect(out).NotTo(BeEmpty())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	// The spoke's own provider-jurisdiction table reclassifies the agent's provider (mistral) as
	// US-hosted: the EU-resident agent loses model access there, on the spoke's say alone, and the
	// hub shows it. Nothing on the hub changes.
	It("follows a condition change made on the cluster itself", func() {
		modelReady := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[0].conditions[?(@.type=="ModelReady")].status}/{.status.placement.clusters[0].conditions[?(@.type=="ModelReady")].reason}`))
			return strings.TrimSpace(out)
		}
		before := modelReady()
		Expect(before).NotTo(HavePrefix("False/ProviderPolicyDenied"))
		Expect(before).NotTo(Equal("/"))
		cmd := exec.Command("kubectl", "--kubeconfig", fleetKubeconfig, "--context", contextPrefix+spokeEU, "apply", "-f", "-")
		cmd.Stdin = strings.NewReader("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: agentidp-provider-jurisdictions, namespace: agentidp-system}\ndata: {mistral: US}\n")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		restore := func() {
			_, _ = spoke("-n", "agentidp-system", "delete", "configmap", "agentidp-provider-jurisdictions", "--ignore-not-found")
		}
		DeferCleanup(restore)
		Eventually(modelReady, 3*time.Minute, 5*time.Second).Should(Equal("False/ProviderPolicyDenied"))

		restore()
		Eventually(modelReady, 3*time.Minute, 5*time.Second).Should(Equal(before))
	})

	It("shows the cluster's conditions as Unknown once it stops reporting (OCM), and as reported once it resumes", func() {
		if fleetBackend() != "ocm" {
			Skip("Karmada reflects status itself: a member that stops reporting goes NotReady, and its agents are placed elsewhere")
		}
		reasons := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={range .status.placement.clusters[0].conditions[*]}{.status}/{.reason} {end}`))
			return strings.TrimSpace(out)
		}
		scale := func(n string) {
			_, err := spoke("-n", "agentidp-system", "scale", "deployment/agentidp-controller-manager", "--replicas="+n)
			Expect(err).NotTo(HaveOccurred())
		}
		scale("0")
		DeferCleanup(func() {
			scale("1")
			_, _ = spoke("-n", "agentidp-system", "rollout", "status", "deployment/agentidp-controller-manager", "--timeout=180s")
		})
		Eventually(func(g Gomega) {
			pairs := strings.Fields(reasons())
			g.Expect(pairs).NotTo(BeEmpty())
			for _, p := range pairs {
				g.Expect(p).To(Equal("Unknown/ReportStale"))
			}
		}, 6*time.Minute, 10*time.Second).Should(Succeed(), "three missed reports, and the hub stops vouching for what the cluster said")
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[0].ready}|{.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Placed")].message}`))
			return strings.TrimSpace(out)
		}, time.Minute, 5*time.Second).Should(And(HavePrefix("Unknown|False|"), ContainSubstring("cannot currently hear from "+spokeEU)))

		scale("1")
		Eventually(reasons, 3*time.Minute, 5*time.Second).ShouldNot(ContainSubstring("ReportStale"))
	})

	It("withdraws the agent, and on OCM its report, when the agent is deleted", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			_, err := spoke("-n", testNamespace, "get", "managedagent", agentName)
			g.Expect(err).To(HaveOccurred(), "the spoke's copy is withdrawn")
			if fleetBackend() == "ocm" {
				_, err = utils.Run(exec.Command("kubectl", "-n", spokeEU, "get", "placedagentreport", reportName))
				g.Expect(err).To(HaveOccurred())
			}
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
