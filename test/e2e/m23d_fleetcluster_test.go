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
// Only agentidp-fleet-admin writes FleetClusters. A cluster whose operator is older than the hub's
// minimum takes no new agents. On Karmada, deleting a member's Cluster withdraws its agents, and
// registering it again freezes its record until the new uid is recorded.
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
		// The backend record's identity, and on Karmada its sync mode.
		Expect(field(spokeEU, "{.status.observed.uid}")).NotTo(BeEmpty())
		if fleetBackend() == "karmada" {
			Expect(field(spokeEU, "{.status.observed.syncMode}")).To(Equal("Pull"))
			Expect(field(spokeEU, "{.status.observed.uid}")).To(Equal(field(spokeEU, "{.spec.backend.karmada.uid}")))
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

	// A label is a property the backend's record of a cluster can carry and a cluster can set on
	// it: one the FleetCluster also sets, differently, is a disagreement.
	It("marks a record inconsistent when the backend's record of the cluster carries a label it contradicts", func() {
		patchRecord := func(labels string) {
			_, err := utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeEU, "--type", "merge", "-p", `{"spec":{"labels":`+labels+`}}`))
			Expect(err).NotTo(HaveOccurred())
		}
		label := func(value string) {
			args := []string{"label", "--overwrite", "managedcluster", spokeEU, "m23d-tier" + value}
			run := func() (string, error) { return utils.Run(exec.Command("kubectl", args...)) }
			if fleetBackend() == "karmada" {
				args[2] = "cluster"
				run = func() (string, error) { return karmada(args...) }
			}
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
		}
		patchRecord(`{"m23d-tier":"gold"}`)
		DeferCleanup(func() { patchRecord("null") })
		label("=silver")
		DeferCleanup(func() { label("-") })
		Eventually(func(g Gomega) {
			g.Expect(conditions(spokeEU)).To(Equal("True/False/SpokeDisagrees"))
			g.Expect(field(spokeEU, `{.status.conditions[?(@.type=="Consistent")].message}`)).To(ContainSubstring("label m23d-tier"))
			g.Expect(field(spokeEU, "{.status.reported.labels.m23d-tier}")).To(Equal("silver"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		label("-")
		Eventually(func() string { return conditions(spokeEU) }, 3*time.Minute, 5*time.Second).Should(Equal("True/True/SpokeAgrees"))
	})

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

	It("lets only fleet admins write FleetClusters, and no user write a cluster's reports", func() {
		const editor, fleetAdmin = "m23d-editor@example.com", "m23d-fleet-admin@example.com"
		for binding, role := range map[string]string{"m23d-editor": "agentidp-editor", "m23d-fleet-admin": "agentidp-fleet-admin"} {
			user := editor
			if role == "agentidp-fleet-admin" {
				user = fleetAdmin
			}
			_, err := utils.Run(exec.Command("kubectl", "create", "clusterrolebinding", binding, "--clusterrole", role, "--user", user))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_, _ = utils.Run(exec.Command("kubectl", "delete", "clusterrolebinding", binding, "--ignore-not-found"))
			})
		}
		// The answer is the last line: kubectl warns first about a cluster-scoped kind with -n.
		can := func(user string, args ...string) string {
			out, _ := utils.Run(exec.Command("kubectl", append([]string{"auth", "can-i", "--as", user}, args...)...))
			lines := strings.Split(strings.TrimSpace(out), "\n")
			return strings.TrimSpace(lines[len(lines)-1])
		}
		Eventually(func(g Gomega) {
			g.Expect(can(editor, "create", "managedagents.platform.agentidp.io", "-n", "default")).To(Equal("yes"), "the editor role works")
			g.Expect(can(editor, "patch", "fleetclusters.platform.agentidp.io")).To(Equal("no"), "an editor cannot move a cluster's jurisdiction")
			g.Expect(can(editor, "create", "placedagentreports.platform.agentidp.io", "-n", spokeEU)).To(Equal("no"))
			g.Expect(can(fleetAdmin, "patch", "fleetclusters.platform.agentidp.io")).To(Equal("yes"))
			g.Expect(can(fleetAdmin, "create", "placedagentreports.platform.agentidp.io", "-n", spokeEU)).To(Equal("no"),
				"only the cluster's reporter writes its reports")
		}, time.Minute, 5*time.Second).Should(Succeed())
	})

	// The hub's minimum is its own chart version; the US spoke's operator is made to report an
	// older one. On Karmada the version reaches the hub only through an agent placed there, so the
	// spec places one first on either lane.
	It("places nothing new on a cluster whose operator is older than the hub's minimum, and keeps what runs there", func() {
		const (
			ns     = "e2e-m23d-skew"
			tenant = "e2e-m23d-skew-tenant"
			spokeU = "agentidp-spoke-us"
		)
		requireSpokesAvailable(spokeU)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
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
		apply := func(manifest string) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(manifest)
			out, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), out)
		}
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "--all", "--wait=true", "--timeout=180s"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
		})
		apply(fmt.Sprintf("apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {residency: us}\n", tenant))
		placed := func(name string) string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", name, "-o",
				`jsonpath={.status.conditions[?(@.type=="Placed")].reason}|{.status.placement.clusters[*].cluster}|{.status.conditions[?(@.type=="Placed")].message}`))
			return strings.TrimSpace(out)
		}
		compatible := func() string {
			return field(spokeU, `{.status.conditions[?(@.type=="Compatible")].status}/{.status.conditions[?(@.type=="Compatible")].reason}`)
		}

		apply(agent("veteran"))
		Eventually(func() string { return placed("veteran") }, 3*time.Minute, 5*time.Second).Should(HavePrefix("Placed|" + spokeU + "|"))
		Eventually(compatible, 3*time.Minute, 5*time.Second).Should(Equal("True/OperatorCurrent"))
		reportedVersion := field(spokeU, "{.status.reported.operatorVersion}")
		Expect(reportedVersion).NotTo(BeEmpty())

		By("the cluster's operator reports an older version")
		setVersion := func(v string) {
			_, err := spoke(spokeU, "-n", "agentidp-system", "set", "env", "deployment/agentidp-controller-manager", "-c", "manager", "OPERATOR_VERSION="+v)
			Expect(err).NotTo(HaveOccurred())
			_, err = spoke(spokeU, "-n", "agentidp-system", "rollout", "status", "deployment/agentidp-controller-manager", "--timeout=180s")
			Expect(err).NotTo(HaveOccurred())
		}
		setVersion("0.0.1")
		DeferCleanup(func() { setVersion(reportedVersion) })
		Eventually(compatible, 3*time.Minute, 5*time.Second).Should(Equal("False/OperatorOutdated"))

		apply(agent("newcomer"))
		Eventually(func() string { return placed("newcomer") }, 2*time.Minute, 5*time.Second).Should(And(
			HavePrefix("NoMatchingClusters||"), ContainSubstring("running an operator older than the hub's minimum")))
		Consistently(func() string { return placed("veteran") }, 30*time.Second, 5*time.Second).Should(
			HavePrefix("Placed|"+spokeU+"|"), "agents already there stay")

		By("the cluster runs a current operator again")
		setVersion(reportedVersion)
		Eventually(compatible, 3*time.Minute, 5*time.Second).Should(Equal("True/OperatorCurrent"))
		Eventually(func() string { return placed("newcomer") }, 3*time.Minute, 5*time.Second).Should(HavePrefix("Placed|" + spokeU + "|"))
	})

	It("withdraws a Karmada member's agents when its Cluster is deleted, freezes it when registered again, and places again once the new uid is recorded", func() {
		if fleetBackend() != "karmada" {
			Skip("Karmada lane only")
		}
		const (
			ns     = "e2e-m23d-reregister"
			tenant = "e2e-m23d-reregister-tenant"
			spokeU = "agentidp-spoke-us"
		)
		requireSpokesAvailable(spokeU)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {residency: us}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: survivor, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: Declarative, systemMessage: "You plan."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  placement: {numberOfClusters: 1}
`, ns, tenant))
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "survivor", "--wait=true", "--timeout=180s"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
		})
		placedOn := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", "survivor", "-o", "jsonpath={.status.placement.clusters[*].cluster}"))
			return strings.TrimSpace(out)
		}
		ready := func() string {
			return field(spokeU, `{.status.conditions[?(@.type=="Ready")].status}/{.status.conditions[?(@.type=="Ready")].reason}`)
		}
		Eventually(placedOn, 3*time.Minute, 5*time.Second).Should(Equal(spokeU))
		oldUID := field(spokeU, "{.spec.backend.karmada.uid}")
		// Whatever happens below, leave the lane usable: the member registered (again, if the spec
		// stopped between deleting and registering it), and its record matching that registration.
		DeferCleanup(func() {
			if _, err := karmada("get", "cluster", spokeU); err != nil {
				_, _ = utils.Run(exec.Command("hack/fleet/karmada-register.sh", spokeU, "us-east"))
			}
			if uid, err := karmada("get", "cluster", spokeU, "-o", "jsonpath={.metadata.uid}"); err == nil && strings.TrimSpace(uid) != "" {
				_, _ = utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeU, "--type", "merge",
					"-p", fmt.Sprintf(`{"spec":{"backend":{"karmada":{"uid":%q}}}}`, strings.TrimSpace(uid))))
			}
		})

		By("deleting the member's Karmada Cluster takes its agents off it")
		// Karmada finishes deleting a member only after its agent has withdrawn every Work there,
		// and each member copy goes through its own finalizer and namespace teardown first:
		// measured at about nine and a half minutes on kind (2026-10-23).
		// Deleting the Cluster terminates its execution space, and with it the Role that is the Pull
		// agent's only grant on the Works there: a Work the agent had not finished withdrawing by
		// then keeps its finalizer for good (Karmada v1.19.0, 2026-12-01). Once that Role is gone,
		// the spec clears what nobody else can.
		_, err = karmada("delete", "cluster", spokeU, "--wait=false")
		Expect(err).NotTo(HaveOccurred())
		execSpace := "karmada-es-" + spokeU
		Eventually(func() error {
			if _, err := karmada("-n", execSpace, "get", "role", "system:karmada:"+spokeU+":agent-work"); err != nil && strings.Contains(err.Error(), "NotFound") {
				out, _ := karmada("-n", execSpace, "get", "work", "-o", "name")
				for _, w := range strings.Fields(out) {
					_, _ = karmada("-n", execSpace, "patch", w, "--type", "merge", "-p", `{"metadata":{"finalizers":null}}`)
				}
			}
			_, err := karmada("get", "cluster", spokeU)
			return err
		}, 15*time.Minute, 10*time.Second).Should(HaveOccurred(), "Karmada removes the Cluster")
		Eventually(ready, 2*time.Minute, 5*time.Second).Should(Equal("False/KarmadaClusterNotFound"))
		Eventually(placedOn, 2*time.Minute, 5*time.Second).Should(BeEmpty())

		By("registered again, the member has a new uid and its record freezes")
		out, err := utils.Run(exec.Command("hack/fleet/karmada-register.sh", spokeU, "us-east"))
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Fields(strings.TrimSpace(out))
		newUID := lines[len(lines)-1]
		Expect(newUID).NotTo(Equal(oldUID))
		Eventually(ready, 3*time.Minute, 5*time.Second).Should(Equal("False/IdentityChanged"))
		Consistently(placedOn, 30*time.Second, 5*time.Second).Should(BeEmpty(), "a frozen cluster takes no new agents")

		By("a fleet admin records the new uid: the agent is placed there again")
		_, err = utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeU, "--type", "merge",
			"-p", fmt.Sprintf(`{"spec":{"backend":{"karmada":{"uid":%q}}}}`, newUID)))
		Expect(err).NotTo(HaveOccurred())
		Eventually(ready, 3*time.Minute, 5*time.Second).Should(HavePrefix("True/"))
		Eventually(placedOn, 3*time.Minute, 5*time.Second).Should(Equal(spokeU))
	})
})
