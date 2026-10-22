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

// M23d (Fleet v2): the hub's FleetCluster record is what placement trusts, and a spoke cannot
// change it. On the Karmada lane a member cannot rewrite its registration, but it can register
// again under the same name, with a new uid: the record then freezes (IdentityChanged) until a
// fleet admin records the uid, and a Push-mode member is refused outright. Each spoke of the fleet lane has a FleetCluster (hack/fleet/bootstrap-fleet.sh) that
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
		// What a spoke says about itself: OCM spokes claim their jurisdiction (ClusterClaims); a
		// Karmada member reports the region it registered with.
		if fleetBackend() == "ocm" {
			Expect(field(spokeEU, "{.status.reported.jurisdiction}")).To(Equal("EU"))
		} else {
			Expect(field(spokeEU, "{.status.reported.region}")).To(Equal("eu-west"))
		}
	})

	It("keeps a spoke that contradicts its record Ready, marks it inconsistent, and recovers when the spoke agrees again", func() {
		if fleetBackend() != "ocm" {
			Skip("a Karmada member cannot rewrite its registration; see the identity specs")
		}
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

	karmadaKubeconfig := os.Getenv("KARMADA_KUBECONFIG")
	if karmadaKubeconfig == "" {
		karmadaKubeconfig = filepath.Join(os.TempDir(), "agentidp-karmada", "karmada-apiserver.config")
	}
	karmada := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", karmadaKubeconfig}, args...)...))
	}

	It("freezes a Karmada member whose identity no longer matches its record, keeps its agents, and readies it when the uid is recorded", func() {
		if fleetBackend() != "karmada" {
			Skip("Karmada lane only")
		}
		const (
			ns     = "e2e-m23d"
			tenant = "e2e-m23d-tenant"
			spokeU = "agentidp-spoke-us"
		)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {residency: us}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: frozen-agent, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  placement: {numberOfClusters: 1}
`, ns, tenant)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "frozen-agent", "--wait=true", "--timeout=180s"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
		})
		placedOn := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", "frozen-agent", "-o", "jsonpath={.status.placement.clusters[*].cluster}"))
			return strings.TrimSpace(out)
		}
		Eventually(placedOn, 3*time.Minute, 5*time.Second).Should(Equal(spokeU))
		oldUID := field(spokeU, "{.spec.backend.karmada.uid}")

		// To the operator a re-registration is a uid that no longer matches the record. Deleting a
		// member's Karmada Cluster for real also revokes the access karmadactl register granted its
		// agent, so the cluster would stay unusable until an admin registers it again; this spec
		// makes the record stale instead, which is the same signal, and leaves the lane intact.
		By("the record no longer matches the member's identity: frozen, its agent kept")
		patchUID := func(uid string) {
			_, err := utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeU, "--type", "merge",
				"-p", fmt.Sprintf(`{"spec":{"backend":{"karmada":{"uid":%q}}}}`, uid)))
			Expect(err).NotTo(HaveOccurred())
		}
		patchUID("00000000-0000-0000-0000-000000000000")
		DeferCleanup(func() { patchUID(oldUID) })
		Eventually(func() string {
			return field(spokeU, `{.status.conditions[?(@.type=="Ready")].status}/{.status.conditions[?(@.type=="Ready")].reason}`)
		}, 2*time.Minute, 5*time.Second).Should(Equal("False/IdentityChanged"))
		Consistently(placedOn, 45*time.Second, 5*time.Second).Should(Equal(spokeU), "a frozen cluster keeps the agents placed on it")

		By("a fleet admin records the member's uid: the cluster is Ready again")
		patchUID(oldUID)
		Eventually(func() string {
			return field(spokeU, `{.status.conditions[?(@.type=="Ready")].status}`)
		}, 3*time.Minute, 5*time.Second).Should(Equal("True"))
	})

	It("refuses a Push-mode Karmada member", func() {
		if fleetBackend() != "karmada" {
			Skip("Karmada lane only")
		}
		const name = "m23d-push"
		cmd := exec.Command("kubectl", "--kubeconfig", karmadaKubeconfig, "apply", "-f", "-")
		cmd.Stdin = strings.NewReader("apiVersion: cluster.karmada.io/v1alpha1\nkind: Cluster\nmetadata: {name: " + name +
			"}\nspec: {syncMode: Push, apiEndpoint: \"https://127.0.0.1:1\", region: eu-west}\n")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "fleetcluster", name, "--ignore-not-found"))
			_, _ = karmada("delete", "cluster", name, "--ignore-not-found", "--wait=false")
		})
		uid, err := karmada("get", "cluster", name, "-o", "jsonpath={.metadata.uid}")
		Expect(err).NotTo(HaveOccurred())
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: FleetCluster\nmetadata: {name: %s}\n"+
			"spec: {backend: {karmada: {cluster: %s, uid: %s}}, jurisdiction: EU, region: eu-west}\n", name, name, strings.TrimSpace(uid)))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			return field(name, `{.status.conditions[?(@.type=="Ready")].status}/{.status.conditions[?(@.type=="Ready")].reason}`)
		}, 2*time.Minute, 5*time.Second).Should(Equal("False/PushModeRefused"))
	})
})
