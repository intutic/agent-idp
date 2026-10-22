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

// M23e (Fleet v2 F6): one agent across both backends. The mixed lane (make fleet-up-mixed) runs
// the OCM lane's spokes plus agentidp-spoke-ch, registered with Karmada and recorded in a
// jurisdiction (CH) and region (ch-north) no other fleet spec asks for, so it changes nothing they
// place. An agent selecting the eu-west and ch-north regions on two clusters lands on the OCM EU
// spoke and the Karmada CH spoke, and its status names each one's backend and carries each one's
// own conditions. Narrowing the selector to ch-north withdraws it from the OCM spoke only;
// switching it to eu-west withdraws it, and its Tenant, from the Karmada spoke; deleting it
// withdraws it from the last one. The same hub scheduler decides every step; only delivery differs.
var _ = Describe("M23e: mixed fleet (one agent placed across an OCM and a Karmada cluster, and withdrawn from each)", Ordered, func() {
	const (
		ns        = "e2e-m23e"
		tenant    = "e2e-m23e-tenant"
		agentName = "spanning-agent"
		spokeEU   = "agentidp-spoke-eu" // OCM
		spokeCH   = "agentidp-spoke-ch" // Karmada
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
	apply := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}
	agent := func(regions ...string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  tenantRef: %s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  placement:
    numberOfClusters: 2
    clusterSelector:
      matchExpressions:
      - {key: fleet.agentidp.io/region, operator: In, values: [%s]}
`, agentName, ns, tenant, strings.Join(regions, ", "))
	}
	// placement renders cluster=backend:applied for each placed cluster, sorted.
	placement := func() string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agentName, "-o",
			`jsonpath={range .status.placement.clusters[*]}{.cluster}={.backend}:{.applied} {end}`))
		pairs := strings.Fields(out)
		slices.Sort(pairs)
		return strings.Join(pairs, " ")
	}
	// conditionSet renders type=status pairs, sorted, from a "type=status " jsonpath listing.
	conditionSet := func(out string) string {
		pairs := strings.Fields(out)
		slices.Sort(pairs)
		return strings.Join(pairs, " ")
	}
	backendOf := func(name string) string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "fleetcluster", name, "-o", "jsonpath={.spec.backend}"))
		switch {
		case strings.Contains(out, `"karmada"`):
			return "karmada"
		case strings.Contains(out, `"ocm"`):
			return "ocm"
		}
		return ""
	}
	onSpoke := func(cluster string, args ...string) bool {
		_, err := spoke(cluster, args...)
		return err == nil
	}

	BeforeAll(func() {
		if backendOf(spokeEU) != "ocm" || backendOf(spokeCH) != "karmada" {
			Skip("mixed fleet lane not bootstrapped (make fleet-up-mixed: " + spokeEU + " on OCM, " + spokeCH + " on Karmada)")
		}
		requireSpokesAvailable(spokeEU, spokeCH)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		apply(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {}\n", tenant))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
		for _, cluster := range []string{spokeEU, spokeCH} {
			_, _ = spoke(cluster, "delete", "ns", ns, "--ignore-not-found", "--wait=false")
			_, _ = spoke(cluster, "delete", "tenant", tenant, "--ignore-not-found")
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			hub, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agentName, "-o", "yaml"))
			records, _ := utils.Run(exec.Command("kubectl", "get", "fleetclusters", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "hub agent:\n%s\nrecords:\n%s\n", hub, records)
		}
	})

	It("places one agent on an OCM cluster and a Karmada cluster, and shows each one's own status", func() {
		apply(agent("eu-west", "ch-north"))
		Eventually(placement, 4*time.Minute, 5*time.Second).Should(
			Equal(spokeCH+"=karmada:true "+spokeEU+"=ocm:true"), "the reserved EU spoke is not eligible; the other two are")

		for _, cluster := range []string{spokeEU, spokeCH} {
			Eventually(func(g Gomega) {
				fromSpoke, err := spoke(cluster, "-n", ns, "get", "managedagent", agentName, "-o",
					`jsonpath={range .status.conditions[*]}{.type}={.status} {end}`)
				g.Expect(err).NotTo(HaveOccurred())
				onHub, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agentName, "-o",
					fmt.Sprintf(`jsonpath={range .status.placement.clusters[?(@.cluster==%q)].conditions[*]}{.type}={.status} {end}`, cluster)))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(conditionSet(onHub)).NotTo(BeEmpty())
				g.Expect(conditionSet(onHub)).To(Equal(conditionSet(fromSpoke)), "the hub shows exactly %s's conditions", cluster)
				g.Expect(onSpoke(cluster, "get", "tenant", tenant)).To(BeTrue(), "the Tenant travels with the agent to %s", cluster)
			}, 4*time.Minute, 5*time.Second).Should(Succeed())
		}
	})

	It("withdraws the agent from the OCM cluster only when the selector leaves just the Karmada one", func() {
		apply(agent("ch-north"))
		Eventually(placement, 3*time.Minute, 5*time.Second).Should(Equal(spokeCH + "=karmada:true"))
		Eventually(func() bool { return onSpoke(spokeEU, "-n", ns, "get", "managedagent", agentName) }, 3*time.Minute, 5*time.Second).
			Should(BeFalse(), "the OCM spoke's copy is withdrawn")
		Consistently(func() bool { return onSpoke(spokeCH, "-n", ns, "get", "managedagent", agentName) }, 30*time.Second, 5*time.Second).
			Should(BeTrue(), "the Karmada spoke keeps its copy")
	})

	It("moves the agent from the Karmada cluster to the OCM one, its Tenant leaving Karmada with it", func() {
		apply(agent("eu-west"))
		Eventually(placement, 3*time.Minute, 5*time.Second).Should(Equal(spokeEU + "=ocm:true"))
		Eventually(func(g Gomega) {
			g.Expect(onSpoke(spokeCH, "-n", ns, "get", "managedagent", agentName)).To(BeFalse(), "the Karmada spoke's copy is withdrawn")
			g.Expect(onSpoke(spokeCH, "get", "tenant", tenant)).To(BeFalse(), "the tenant's last agent there took its Tenant along")
			g.Expect(onSpoke(spokeEU, "-n", ns, "get", "managedagent", agentName)).To(BeTrue())
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("withdraws the agent from the last cluster when it is deleted", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return onSpoke(spokeEU, "-n", ns, "get", "managedagent", agentName) }, 3*time.Minute, 5*time.Second).
			Should(BeFalse())
	})
})
