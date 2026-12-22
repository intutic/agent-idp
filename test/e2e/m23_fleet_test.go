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

// M23's fleet lane: three kind clusters from hack/fleet/bootstrap-fleet.sh — the dev cluster
// as OCM hub, plus EU and US spokes declaring jurisdiction.agentidp.io ClusterClaims. A placed
// agent of an EU-resident tenant lands only on the EU spoke; changing the tenant's residency to
// US moves it; the spoke's own operator reconciles it and its phase feeds back to the hub; a
// placement contradicting residency is denied at admission; deleting the agent withdraws it.
//
// The spokes run the operator's spoke profile (no kagent, LiteLLM, ...), so a spoke agent
// reports its facets' real, not-Ready state; what this gate proves is placement, propagation,
// and feedback — whatever the spoke reports reaches the hub.
//
// Skipped unless the fleet lane exists (it is opt-in and heavier than the single-cluster lanes).
var _ = Describe("M23: fleet (3-kind-cluster lane: agent placed only on jurisdiction-matching spoke; residency change re-places; spoke status feeds back to hub; violating placement denied)", Ordered, func() {
	const (
		testNamespace = "e2e-m23"
		tenantName    = "e2e-m23-tenant"
		agentName     = "fleet-agent"
		clusterSet    = "agentidp-fleet"
		spokeEU       = "agentidp-spoke-eu"
		spokeUS       = "agentidp-spoke-us"
	)
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	// The ManagedCluster names are the same on either lane; only the kubeconfig context naming
	// differs (kind's "kind-<cluster>" vs the GKE lane's "gke-<ManagedCluster>"), so the prefix
	// is all this gate needs to run unchanged against real clusters in real regions.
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
	// clusterSetLine is the deprecated placement.clusterSet, which this spec keeps exercising on
	// the OCM lane; Karmada clusters belong to no OCM ManagedClusterSet.
	clusterSetLine := func() string {
		if fleetBackend() == "ocm" {
			return "    clusterSet: " + clusterSet + "\n"
		}
		return ""
	}
	agentManifest := func(extraClaims string) string {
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
  placement:
    numberOfClusters: 1
%s%s`, agentName, testNamespace, tenantName, clusterSetLine(), extraClaims)
	}
	hubPlacement := func() string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
			`jsonpath={.status.placement.jurisdiction}|{.status.placement.clusters[*].cluster}|{.status.placement.clusters[*].applied}`))
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	spokeHasAgent := func(cluster string) bool {
		_, err := spoke(cluster, "-n", testNamespace, "get", "managedagent", agentName)
		return err == nil
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run hack/fleet/bootstrap-fleet.sh): " + err.Error())
		}
		requireSpokesAvailable(spokeEU, spokeUS)
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  residency: eu
`, tenantName))).To(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		for _, c := range []string{spokeEU, spokeUS} {
			// Namespaces and Tenants are orphaned on the spokes by design (they may be shared).
			_, _ = spoke(c, "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false")
			_, _ = spoke(c, "delete", "tenant", tenantName, "--ignore-not-found")
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "-o", "yaml"))
			works, _ := utils.Run(exec.Command("kubectl", "get", "manifestworks", "-A", "-l", "platform.agentidp.io/owner-name="+agentName, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "hub objects:\n%s\nworks:\n%s\n", out, works)
		}
	})

	It("denies a placement whose jurisdiction claim contradicts the tenant's residency", func() {
		err := apply(agentManifest(`    requiredClaims:
    - name: jurisdiction.agentidp.io
      values: [US]
`))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("residency confines this agent to jurisdiction EU"))
	})

	It("places the EU tenant's agent only on the EU spoke, and the spoke's status feeds back", func() {
		Expect(apply(agentManifest(""))).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(hubPlacement()).To(Equal("EU|" + spokeEU + "|true"))
		}, 180*time.Second, 5*time.Second).Should(Succeed())

		By("the spoke's own operator reconciles the agent, and its phase reaches the hub")
		var spokePhase string
		Eventually(func(g Gomega) {
			var err error
			spokePhase, err = spoke(spokeEU, "-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.status.phase}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(spokePhase).NotTo(BeEmpty())
			hubPhase, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", "jsonpath={.status.placement.clusters[0].phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(hubPhase).To(Equal(spokePhase))
		}, 180*time.Second, 5*time.Second).Should(Succeed())

		spokeSpec, err := spoke(spokeEU, "-n", testNamespace, "get", "managedagent", agentName, "-o", "jsonpath={.spec.placement}")
		Expect(err).NotTo(HaveOccurred())
		Expect(spokeSpec).To(BeEmpty(), "the spoke copy runs locally, without placement")
		Expect(spokeHasAgent(spokeUS)).To(BeFalse(), "an EU-resident agent must never reach the US spoke")
	})

	It("re-places the agent when the tenant's residency changes", func() {
		_, err := utils.Run(exec.Command("kubectl", "patch", "tenant", tenantName, "--type=merge", "-p", `{"spec":{"residency":"us"}}`))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(hubPlacement()).To(Equal("US|" + spokeUS + "|true"))
		}, 240*time.Second, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(spokeHasAgent(spokeUS)).To(BeTrue())
			g.Expect(spokeHasAgent(spokeEU)).To(BeFalse(), "withdrawing the ManifestWork removes the agent from the EU spoke")
		}, 180*time.Second, 5*time.Second).Should(Succeed())
	})

	It("withdraws the agent from every spoke when it is deleted on the hub", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(spokeHasAgent(spokeUS)).To(BeFalse())
			g.Expect(spokeHasAgent(spokeEU)).To(BeFalse())
		}, 120*time.Second, 5*time.Second).Should(Succeed())
		// A Karmada-only hub serves no ManifestWorks (it passed before only with an OCM lane's CRDs left behind).
		if fleetBackend() == "ocm" {
			works, err := utils.Run(exec.Command("kubectl", "get", "manifestworks", "-A", "-l", "platform.agentidp.io/owner-name="+agentName, "-o", "name"))
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(works)).To(BeEmpty())
		}
	})

	// Part 1 S7: the EU spoke runs kagent 1.0 on Agent Substrate (SUBSTRATE_SPOKES in
	// hack/fleet/bootstrap-fleet.sh). A Declarative agent placed there becomes an AgentTemplate +
	// Harness in a WorkerPool the spoke's own Workspace reconciler provisions from the Workspace
	// that travelled with the agent — the namespace is onboarded on the spoke exactly as on the hub.
	It("runs a Declarative agent placed on the Substrate spoke: the Workspace travels, the spoke provisions its pool, the AgentTemplate becomes ready", func() {
		if out, err := spoke(spokeEU, "get", "crd", "agenttemplates.api.kagent.dev", "-o", "name"); err != nil || strings.TrimSpace(out) == "" {
			Skip("the EU spoke runs no kagent 1.0 (bootstrap the fleet with SUBSTRATE_SPOKES=" + spokeEU + ")")
		}
		const substrateAgent = "substrate-agent"
		// The spoke profile runs no LiteLLM, so the agent uses a provider kagent speaks natively;
		// that provider is US-hosted, so the tenant drops its EU residency and the placement asks
		// for the EU region by claim instead.
		_, err := utils.Run(exec.Command("kubectl", "patch", "tenant", tenantName, "--type=merge", "-p", `{"spec":{"residency":null}}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata:
  name: team
  namespace: %[1]s
spec:
  tenantRef: %[2]s
---
apiVersion: v1
kind: Secret
metadata:
  name: model-key
  namespace: %[1]s
stringData: {api-key: sk-dummy-not-used}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %[3]s
  namespace: %[1]s
spec:
  tenantRef: %[2]s
  harness:
    type: Declarative
    systemMessage: "You plan."
  model:
    backend: ExternalAPI
    provider: openai
    model: gpt-4o-mini
    apiKeySecret: model-key
  placement:
    numberOfClusters: 1
%[4]s    requiredClaims:
    - name: region.agentidp.io
      values: [eu-west]
`, testNamespace, tenantName, substrateAgent, clusterSetLine()))).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", substrateAgent, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		})

		By("placed on the EU spoke only")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", substrateAgent, "-o",
				`jsonpath={.status.placement.clusters[*].cluster}|{.status.placement.clusters[*].applied}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(spokeEU + "|true"))
		}, 180*time.Second, 5*time.Second).Should(Succeed())

		By("the model key is the spoke's to provide: Secrets never travel with a placement")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "--kubeconfig", fleetKubeconfig, "--context", contextPrefix+spokeEU, "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("apiVersion: v1\nkind: Secret\nmetadata: {name: model-key, namespace: %s}\nstringData: {api-key: sk-dummy-not-used}\n", testNamespace))
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 120*time.Second, 5*time.Second).Should(Succeed())

		By("the spoke onboards the namespace from the Workspace that travelled with the agent")
		Eventually(func(g Gomega) {
			out, err := spoke(spokeEU, "-n", testNamespace, "get", "workspace", "team", "-o",
				`jsonpath={.status.conditions[?(@.type=="WorkerPoolReady")].status}`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 300*time.Second, 5*time.Second).Should(Succeed())

		By("the spoke's operator renders the agent onto Substrate and kagent admits the template")
		Eventually(func(g Gomega) {
			out, err := spoke(spokeEU, "-n", testNamespace, "get", "managedagent", substrateAgent, "-o",
				`jsonpath={.status.conditions[?(@.type=="HarnessReady")].reason}`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("AgentReady"))
		}, 300*time.Second, 5*time.Second).Should(Succeed())
		out, err := spoke(spokeEU, "-n", testNamespace, "get", "agenttemplates,harnesses", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("agenttemplate.api.kagent.dev/" + substrateAgent))
	})
})

// requireSpokesAvailable skips the fleet specs when the hub still lists a spoke that is no
// longer reachable. Found 2026-09-24 running the whole suite: the spoke kind clusters had been
// torn down but the hub kept their ManagedClusters (Available=Unknown) and the fleet kubeconfig
// file was still on disk, so both fleet suites ran for six minutes and failed on placement
// instead of skipping like an un-bootstrapped lane.
func requireSpokesAvailable(spokes ...string) {
	for _, name := range spokes {
		out, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", name, "-o",
			`jsonpath={.status.conditions[?(@.type=="Available")].status}`))
		if err != nil || strings.TrimSpace(out) != "True" {
			Skip(fmt.Sprintf("fleet spoke %s is not Available on the hub (%q, %v) — re-run the fleet bootstrap", name, strings.TrimSpace(out), err))
		}
	}
}

// fleetBackend is the backend the fleet lane's spokes are recorded with: "ocm"
// (hack/fleet/bootstrap-fleet.sh) or "karmada" (hack/fleet/bootstrap-fleet-karmada.sh). Both lanes
// use the same spoke names, so a spec reads it from the EU spoke's FleetCluster.
func fleetBackend() string {
	out, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", "agentidp-spoke-eu", "-o", "jsonpath={.spec.backend.karmada.cluster}"))
	if err == nil && strings.TrimSpace(out) != "" {
		return "karmada"
	}
	return "ocm"
}
