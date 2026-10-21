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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M23d (Fleet v2): the hub's FleetCluster record is what placement trusts, and a spoke cannot
// change it. Each spoke of the fleet lane has a FleetCluster (hack/fleet/bootstrap-fleet.sh) that
// turns Ready once OCM reports the cluster available and agrees with its claims. A spoke that
// rewrites one of its own ClusterClaims makes its record Consistent=False (SpokeDisagrees, with
// an event) and stays Ready: what a cluster says about itself is checked, never obeyed. The claim
// rewritten is region, which no fleet spec places on, so the rest of the lane is undisturbed.
var _ = Describe("M23d: FleetCluster (the hub's record of each spoke is checked against what the spoke claims, never overridden by it)", Ordered, func() {
	const spokeEU = "agentidp-spoke-eu"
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
	field := func(name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "fleetcluster", name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}
	conditions := func(name string) string {
		return field(name, `{.status.conditions[?(@.type=="Ready")].status}/{.status.conditions[?(@.type=="Consistent")].status}/{.status.conditions[?(@.type=="Consistent")].reason}`)
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeEU)); err != nil {
			Skip("fleet lane has no FleetClusters (re-run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
	})

	It("reports every spoke's record Ready and consistent with its claims", func() {
		out, err := utils.Run(exec.Command("kubectl", "get", "fleetclusters", "-o", "jsonpath={.items[*].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		names := strings.Fields(out)
		Expect(names).To(ContainElements(spokeEU, "agentidp-spoke-us"))
		for _, name := range names {
			Eventually(func(g Gomega) {
				got := conditions(name)
				if field(name, "{.spec.tenant}") != "" && strings.HasPrefix(got, "False") {
					// A reserved spoke's tenant is created by the specs that use it (M23b).
					g.Expect(field(name, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("TenantNotFound"))
					return
				}
				g.Expect(got).To(Equal("True/True/SpokeAgrees"), name)
			}, 2*time.Minute, 5*time.Second).Should(Succeed())
		}
		Expect(field(spokeEU, "{.status.reported.jurisdiction}")).To(Equal("EU"))
	})

	It("keeps a spoke that contradicts its record Ready, marks it inconsistent, and recovers when the spoke agrees again", func() {
		original, err := spoke(spokeEU, "get", "clusterclaim", "region.agentidp.io", "-o", "jsonpath={.spec.value}")
		Expect(err).NotTo(HaveOccurred())
		restore := func() {
			_, _ = spoke(spokeEU, "patch", "clusterclaim", "region.agentidp.io", "--type", "merge",
				"-p", `{"spec":{"value":"`+strings.TrimSpace(original)+`"}}`)
		}
		DeferCleanup(restore)

		_, err = spoke(spokeEU, "patch", "clusterclaim", "region.agentidp.io", "--type", "merge", "-p", `{"spec":{"value":"us-east"}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(conditions(spokeEU)).To(Equal("True/False/SpokeDisagrees"))
			g.Expect(field(spokeEU, "{.status.reported.region}")).To(Equal("us-east"))
			g.Expect(field(spokeEU, "{.spec.region}")).To(Equal("eu-west"), "the spoke cannot change the record")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		events, err := utils.Run(exec.Command("kubectl", "get", "events", "-A", "--field-selector",
			"involvedObject.kind=FleetCluster,involvedObject.name="+spokeEU+",reason=SpokeDisagrees", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(events)).NotTo(BeEmpty(), "a SpokeDisagrees event is recorded")

		restore()
		Eventually(func(g Gomega) {
			g.Expect(conditions(spokeEU)).To(Equal("True/True/SpokeAgrees"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
