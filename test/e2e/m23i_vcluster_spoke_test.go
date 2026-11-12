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

// M23i: a vCluster as a fleet spoke (provider-hub slice 10). hack/fleet/bootstrap-fleet-vcluster.sh
// (make fleet-up-vcluster) adds agentidp-spoke-vc, a vCluster on the hub's own nodes claiming
// jurisdiction SG. An agent requiring SG is placed there, applied by the operator running inside
// the vCluster, and reported back to the hub, as on a kind spoke.
var _ = Describe("M23i: a vCluster as a fleet spoke (placed, applied and reported like a kind spoke)", Ordered, func() {
	const (
		testNamespace = "e2e-m23i"
		tenantName    = "e2e-m23i-tenant"
		agentName     = "vc-agent"
		spokeVC       = "agentidp-spoke-vc"
	)
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	spoke := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", fleetKubeconfig, "--context", "kind-" + spokeVC}, args...)...))
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped: " + err.Error())
		}
		if _, err := spoke("get", "--raw", "/readyz"); err != nil {
			Skip("no vCluster spoke (make fleet-up-vcluster): " + err.Error())
		}
		requireSpokesAvailable(spokeVC)
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %s}
spec: {}
`, tenantName))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		_, _ = spoke("delete", "ns", testNamespace, "--ignore-not-found", "--wait=false")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "-o", "yaml"))
			fc, _ := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeVC, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "agents:\n%s\nfleetcluster:\n%s\n", out, fc)
		}
	})

	It("places an agent requiring its jurisdiction there, and the vCluster's operator applies and reports it", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: mistral, model: mistral-small}
  placement:
    numberOfClusters: 1
    requiredClaims:
    - {name: jurisdiction.agentidp.io, values: [SG]}
`, testNamespace, tenantName, agentName))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.placement.clusters[*].cluster}|{.status.placement.clusters[*].applied}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(spokeVC + "|true"))
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := spoke("-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.status.conditions[*].type}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty(), "the vCluster's operator reconciled the placed agent")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
