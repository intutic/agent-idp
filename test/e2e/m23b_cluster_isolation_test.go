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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M23b: Tenant.spec.isolationMode=cluster on the fleet lane, in Fleet v2's form.
// hack/fleet/bootstrap-fleet.sh adds a third spoke whose FleetCluster is reserved for one tenant
// (spec.tenant); the tenant itself declares only isolationMode=cluster. This gate is the
// isolation claim a regulated customer audits:
//
//   - the Tenant reports which clusters are reserved for it, before any agent exists;
//   - an agent of the tenant that is not placed is denied;
//   - another tenant's agent selecting the reserved spoke is never placed there;
//   - the tenant's agent lands only on the reserved spoke — never on the shared EU spoke,
//     although both are in jurisdiction EU and the tenant is EU-resident;
//   - deleting it withdraws it.
//
// The deprecated clusterSet form of the same rules is covered by the webhook envtests; M23 runs
// the deprecated placement fields live.
//
// Skipped unless the fleet lane exists with the reserved spoke's FleetCluster.
var _ = Describe("M23b: cluster isolation (a cluster-isolated tenant's agents run only on its reserved spoke; unplaced agents denied; other tenants kept off)", Ordered, func() {
	const (
		testNamespace = "e2e-m23b"
		sharedTenant  = "e2e-m23b-shared"
		agentName     = "isolated-agent"
		spokeEU       = "agentidp-spoke-eu"
	)
	reservedTenant := os.Getenv("FLEET_RESERVED_TENANT")
	if reservedTenant == "" {
		reservedTenant = "acme"
	}
	reservedSet := "tenant-" + reservedTenant // the reserved spoke's OCM ClusterSet
	reservedSpoke := "agentidp-spoke-" + reservedTenant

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
	apply := func(manifest string) error {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	agentManifest := func(name, tenant, placement string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  tenantRef: %s
  harness:
    type: Declarative
    systemMessage: "You plan."
  model:
    backend: ExternalAPI
    provider: mistral
    model: mistral-small
%s`, name, testNamespace, tenant, placement)
	}
	placedAnywhere := "  placement: {}\n"
	selectingSet := func(clusterSet string) string {
		return "  placement:\n    clusterSelector:\n      matchLabels: {fleet.agentidp.io/cluster-set: " + clusterSet + "}\n"
	}
	spokeHasAgent := func(cluster string) bool {
		_, err := spoke(cluster, "-n", testNamespace, "get", "managedagent", agentName)
		return err == nil
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		if out, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", reservedSpoke, "-o", "jsonpath={.spec.tenant}")); err != nil || strings.TrimSpace(out) != reservedTenant {
			Skip("fleet lane has no FleetCluster reserved for " + reservedTenant + " (re-run hack/fleet/bootstrap-fleet.sh)")
		}
		requireSpokesAvailable(reservedSpoke, "agentidp-spoke-eu")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  isolationMode: cluster
  residency: eu
---
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  residency: eu
`, reservedTenant, sharedTenant))).To(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", reservedTenant, sharedTenant, "--ignore-not-found"))
		for _, c := range []string{reservedSpoke, spokeEU} {
			_, _ = spoke(c, "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false")
			_, _ = spoke(c, "delete", "tenant", reservedTenant, "--ignore-not-found")
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "get", "tenant", reservedTenant, "-o", "yaml"))
			hub, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "-o", "yaml"))
			fcs, _ := utils.Run(exec.Command("kubectl", "get", "fleetclusters", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "tenant:\n%s\nhub agents:\n%s\nfleet clusters:\n%s\n", out, hub, fcs)
		}
	})

	It("reports the reserved spoke on the Tenant before any agent exists", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "tenant", reservedTenant, "-o",
				`jsonpath={.status.reservedClusters[*]}|{.status.conditions[?(@.type=="ClusterIsolationReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(reservedSpoke + "|True"))
		}, 180*time.Second, 5*time.Second).Should(Succeed())
	})

	It("denies the tenant's agent when it is not placed", func() {
		err := apply(agentManifest(agentName, reservedTenant, ""))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("isolationMode=cluster"))
		Expect(err.Error()).To(ContainSubstring("set spec.placement"))
	})

	It("never places another tenant's agent on the reserved spoke, even when it selects that spoke's ClusterSet", func() {
		Expect(apply(agentManifest("intruder", sharedTenant, selectingSet(reservedSet)))).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "intruder", "--wait=true", "--timeout=120s"))
		})
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "intruder", "-o",
				`jsonpath={.status.conditions[?(@.type=="Placed")].reason}|{.status.conditions[?(@.type=="Placed")].message}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HavePrefix("NoMatchingClusters|"))
			g.Expect(out).To(ContainSubstring("reserved for another tenant"))
		}, 120*time.Second, 5*time.Second).Should(Succeed())
		Expect(spokeHasAgent(reservedSpoke)).To(BeFalse())
	})

	It("places the tenant's agent only on the reserved spoke, not on the shared EU spoke it also matches by jurisdiction", func() {
		Expect(apply(agentManifest(agentName, reservedTenant, placedAnywhere))).To(Succeed())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.jurisdiction}|{.status.placement.clusters[*].cluster}|{.status.placement.clusters[*].applied}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("EU|" + reservedSpoke + "|true"))
		}, 180*time.Second, 5*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(spokeHasAgent(reservedSpoke)).To(BeTrue())
		}, 120*time.Second, 5*time.Second).Should(Succeed())
		Expect(spokeHasAgent(spokeEU)).To(BeFalse(), "the shared EU spoke matches on jurisdiction alone and must never receive it")

		spokeTenant, err := spoke(reservedSpoke, "get", "tenant", reservedTenant, "-o", "jsonpath={.spec.isolationMode}")
		Expect(err).NotTo(HaveOccurred())
		Expect(spokeTenant).To(Equal("cluster"), "the propagated Tenant keeps its declaration on the spoke")
	})

	It("withdraws the agent from the reserved spoke when it is deleted on the hub", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(spokeHasAgent(reservedSpoke)).To(BeFalse())
		}, 120*time.Second, 5*time.Second).Should(Succeed())
	})
})
