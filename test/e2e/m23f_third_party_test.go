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

// M23f (Fleet v2 F5): clusters a third party runs, and the cordon. The US spoke is recorded as
// ThirdParty for the length of the spec. A US-resident tenant that has not opted in gets nothing
// placed there (the only US cluster), and is told why; once it allows third-party clusters its agent
// lands there and the agent's status says who runs the cluster. Cordoning the cluster keeps that
// agent and refuses a new one, until the cordon is lifted. Deleting its record withdraws both
// agents; recording it again places them back. Runs on either fleet lane.
var _ = Describe("M23f: third-party clusters and the cordon (a tenant opts in to clusters it does not control; a cordon stops new placements only)", Ordered, func() {
	const (
		ns      = "e2e-m23f"
		tenant  = "e2e-m23f-tenant"
		spokeUS = "agentidp-spoke-us"
	)
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	contextPrefix := os.Getenv("FLEET_CONTEXT_PREFIX")
	if contextPrefix == "" {
		contextPrefix = "kind-"
	}
	apply := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}
	agent := func(name string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  tenantRef: %s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  placement: {numberOfClusters: 1}
`, name, ns, tenant)
	}
	placement := func(name string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", name, "-o",
			`jsonpath={.status.conditions[?(@.type=="Placed")].reason}|{.status.placement.clusters[*].cluster}|{.status.placement.clusters[*].operator}|{.status.conditions[?(@.type=="Placed")].message}`))
		return strings.TrimSpace(out)
	}
	patchRecord := func(patch string) {
		_, err := utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeUS, "--type", "merge", "-p", patch))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS)); err != nil {
			Skip("fleet lane not bootstrapped (no FleetCluster " + spokeUS + ")")
		}
		requireSpokesAvailable(spokeUS)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		apply(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {residency: us}\n", tenant))
		patchRecord(`{"spec":{"operator":"ThirdParty"}}`)
		DeferCleanup(func() { patchRecord(`{"spec":{"operator":"Platform","cordoned":false}}`) })
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "--all", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents", "-o", "yaml"))
			fc, _ := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "agents:\n%s\nrecord:\n%s\n", out, fc)
		}
	})

	It("places nothing on a third-party cluster for a tenant that has not opted in, and says why", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(agent("first"))
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("no FleetCluster currently qualifies for this placement"), "admission warns, and admits")
		Eventually(func() string { return placement("first") }, 2*time.Minute, 5*time.Second).Should(And(
			HavePrefix("NoMatchingClusters|||"), ContainSubstring("run by a third party, which the tenant does not allow")))
	})

	It("places the agent there once the tenant allows third-party clusters, and shows who runs it", func() {
		apply(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec:\n  residency: us\n  placement: {allowThirdPartyClusters: true}\n", tenant))
		Eventually(func() string { return placement("first") }, 3*time.Minute, 5*time.Second).Should(
			HavePrefix("Placed|" + spokeUS + "|ThirdParty|"))
	})

	It("keeps the agent on a cordoned cluster, refuses a new one there, and places it once uncordoned", func() {
		patchRecord(`{"spec":{"cordoned":true}}`)
		apply(agent("second"))
		Eventually(func() string { return placement("second") }, 2*time.Minute, 5*time.Second).Should(And(
			HavePrefix("NoMatchingClusters|||"), ContainSubstring("cordoned")))
		Consistently(func() string { return placement("first") }, 30*time.Second, 5*time.Second).Should(
			HavePrefix("Placed|"+spokeUS+"|"), "a cordon stops new placements only")

		patchRecord(`{"spec":{"cordoned":false}}`)
		Eventually(func() string { return placement("second") }, 3*time.Minute, 5*time.Second).Should(
			HavePrefix("Placed|" + spokeUS + "|"))
	})

	It("withdraws every agent from a cluster whose record is deleted, and places them again once it is recorded again", func() {
		spec, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS, "-o", "jsonpath={.spec}"))
		Expect(err).NotTo(HaveOccurred())
		record := fmt.Sprintf(`{"apiVersion":"platform.agentidp.io/v1beta1","kind":"FleetCluster","metadata":{"name":%q},"spec":%s}`, spokeUS, spec)
		rerecord := func() {
			if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS)); err == nil {
				return
			}
			apply(record)
		}
		DeferCleanup(rerecord) // the rest of the lane needs the record

		_, err = utils.Run(exec.Command("kubectl", "delete", "fleetcluster", spokeUS, "--wait=true", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		for _, name := range []string{"first", "second"} {
			Eventually(func() string { return placement(name) }, 2*time.Minute, 5*time.Second).Should(HavePrefix("NoMatchingClusters|||"))
		}
		Eventually(func() error {
			_, err := utils.Run(exec.Command("kubectl", "--kubeconfig", fleetKubeconfig, "--context", contextPrefix+spokeUS,
				"-n", ns, "get", "managedagent", "first"))
			return err
		}, 3*time.Minute, 5*time.Second).Should(HaveOccurred(), "the cluster's copy is withdrawn")

		rerecord()
		for _, name := range []string{"first", "second"} {
			Eventually(func() string { return placement(name) }, 3*time.Minute, 5*time.Second).Should(HavePrefix("Placed|" + spokeUS + "|"))
		}
	})
})
