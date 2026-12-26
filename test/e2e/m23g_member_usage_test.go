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
	"encoding/json"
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

// M23g (Fleet v2): usage a member cluster reports. The US spoke runs the metering pipeline
// (hack/fleet/spoke-values-metered.yaml); the spec writes usage rows for a placed agent into the
// spoke's own usage-postgres, as its LiteLLM and gateway would, and checks the hub:
//   - stores the spoke's hourly totals as member rows under the spoke's FleetCluster, and a later
//     report of the same hour replaces it rather than adding to it;
//   - exports a settled hour to billing when the cluster is one the platform runs, and not when a
//     third party runs it (TelemetryPolicy billing.memberReported's defaults);
//   - keeps the usage once the agent is withdrawn.
//
// Runs on either fleet lane: the OCM spoke reports in its PlacedAgentReport, the Karmada member
// in its status.
var _ = Describe("M23g: member-reported usage (a placed agent's usage, as its cluster metered it, reaches the hub and its billing)", Ordered, func() {
	const (
		ns             = "e2e-m23g"
		tenant         = "e2e-m23g-tenant"
		spokeUS        = "agentidp-spoke-us"
		operatorNS     = "agentidp-system"
		billingAccount = "acct-e2e-m23g"
		tokenSecret    = "billing-token"
		mockBilling    = "http://mock-billing.agentidp-system.svc.cluster.local:8080"
		billingToken   = "e2e-billing-token-not-real" // values testDoubles.mockBilling.token
		curlPod        = "e2e-m23g-curl"
	)
	// A name of its own per run: the hub keeps member rows by cluster, agent and hour, so a second
	// lane run within the same hours would otherwise find (and pass on) the first run's rows.
	agentName := fmt.Sprintf("metered-%d", time.Now().Unix()%100000)
	alias := "ma-" + ns + "-" + agentName
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	contextPrefix := os.Getenv("FLEET_CONTEXT_PREFIX")
	if contextPrefix == "" {
		contextPrefix = "kind-"
	}
	var hour, settled, older time.Time

	psqlOn := func(context []string, query string) (string, error) {
		args := append(append([]string{}, context...), "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query)
		out, err := utils.Run(exec.Command("kubectl", args...))
		return strings.TrimSpace(out), err
	}
	hub := func(query string) string {
		out, err := psqlOn(nil, query)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	spoke := func(query string) {
		_, err := psqlOn([]string{"--kubeconfig", fleetKubeconfig, "--context", contextPrefix + spokeUS}, query)
		Expect(err).NotTo(HaveOccurred())
	}
	// meter writes one usage row on the spoke, as its LiteLLM (tokens) or gateway (a2a_calls) would.
	meter := func(key string, at time.Time, meterName, source string, value float64) {
		spoke(fmt.Sprintf(`INSERT INTO usage_events (idempotency_key, ts, tenant, agent, meter, value, source)
			VALUES ('e2e-m23g-%s-%d', to_timestamp(%d), '%s', '%s', '%s', %g, '%s') ON CONFLICT DO NOTHING;`,
			key, time.Now().UnixNano(), at.Unix(), tenant, alias, meterName, value, source))
	}
	hubMember := func(meterName string, at time.Time) string {
		return hub(fmt.Sprintf(`SELECT coalesce(sum(value), 0) || '|' || coalesce(max(cluster), '') || '|' || coalesce(max(cluster_operator), '')
			FROM usage_events WHERE source = 'member' AND agent = '%s' AND meter = '%s' AND ts = to_timestamp(%d);`, alias, meterName, at.Unix()))
	}
	apply := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}
	patchRecord := func(patch string) {
		_, err := utils.Run(exec.Command("kubectl", "patch", "fleetcluster", spokeUS, "--type", "merge", "-p", patch))
		Expect(err).NotTo(HaveOccurred())
	}
	billed := func(g Gomega) []string {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPod, "--", "sh", "-c",
			fmt.Sprintf(`curl -sS -m 10 '%s/received?agent=%s'`, mockBilling, alias)))
		g.Expect(err).NotTo(HaveOccurred())
		var events []struct {
			ID string `json:"id"`
		}
		g.Expect(json.Unmarshal([]byte(out), &events)).To(Succeed(), "mock-billing answered %q", out)
		ids := make([]string, 0, len(events))
		for _, e := range events {
			ids = append(ids, e.ID)
		}
		return ids
	}
	memberKey := func(meterName string, at time.Time) string {
		return fmt.Sprintf("member:%s:%s:%s:%d", spokeUS, alias, meterName, at.Unix())
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "fleetcluster", spokeUS)); err != nil {
			Skip("fleet lane not bootstrapped (no FleetCluster " + spokeUS + ")")
		}
		if _, err := psqlOn([]string{"--kubeconfig", fleetKubeconfig, "--context", contextPrefix + spokeUS}, "SELECT 1"); err != nil {
			Skip(spokeUS + " runs no metering (bootstrap the fleet lane with it in METERED_SPOKES): " + err.Error())
		}
		requireSpokesAvailable(spokeUS)
		// Taken here, not when the suite starts: the lane runs for longer than an hour stays unbilled.
		hour = time.Now().UTC().Truncate(time.Hour)
		settled, older = hour.Add(-2*time.Hour), hour.Add(-3*time.Hour)
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "create", "secret", "generic", tokenSecret, "--from-literal=token="+billingToken))
		// Third-party clusters are allowed from the start, so recording the spoke as ThirdParty
		// later keeps the agent where it is.
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %s}
spec:
  residency: us
  billingAccountRef: %s
  placement: {allowThirdPartyClusters: true}
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata: {name: e2e-m23g-billing, namespace: %s}
spec:
  default: true
  billing:
    exporter: openmeter
    endpoint: %s
    credentialSecretRef: %s
---
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  tenantRef: %s
  harness: {type: Declarative, systemMessage: "You are metered."}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini}
  placement: {numberOfClusters: 1}
`, tenant, billingAccount, ns, mockBilling, tokenSecret, curlPod, ns, agentName, ns, tenant))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { patchRecord(`{"spec":{"operator":"Platform"}}`) })
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", "--all", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents", "-o", "yaml"))
			rows, _ := psqlOn(nil, fmt.Sprintf(`SELECT idempotency_key, ts, meter, value, cluster, cluster_operator, exported_at FROM usage_events WHERE agent = '%s' ORDER BY ts;`, alias))
			_, _ = fmt.Fprintf(GinkgoWriter, "agents:\n%s\nhub usage_events:\n%s\n", out, rows)
		}
	})

	It("stores the spoke's hourly totals under its FleetCluster, and a later report of an hour replaces it", func() {
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="Placed")].reason}|{.status.placement.clusters[*].cluster}`))
			return strings.TrimSpace(out)
		}, 3*time.Minute, 5*time.Second).Should(Equal("Placed|" + spokeUS))

		meter("settled-a", settled.Add(5*time.Minute), "tokens_in", "litellm", 100)
		meter("settled-b", settled.Add(40*time.Minute), "tokens_in", "litellm", 20)
		meter("settled-calls", settled.Add(10*time.Minute), "a2a_calls", "gateway", 3)
		meter("audit", settled.Add(10*time.Minute), "tokens_in", "guardian", 999) // an audit copy: never reported
		meter("now", hour.Add(time.Minute), "tokens_in", "litellm", 40)
		Eventually(func() []string {
			return []string{hubMember("tokens_in", settled), hubMember("a2a_calls", settled), hubMember("tokens_in", hour)}
		}, 3*time.Minute, 5*time.Second).Should(Equal([]string{
			"120|" + spokeUS + "|Platform", "3|" + spokeUS + "|Platform", "40|" + spokeUS + "|Platform"}))

		By("every later report of the same hours replaces, never adds")
		Consistently(func() string { return hubMember("tokens_in", settled) }, 2*time.Minute, 10*time.Second).Should(Equal("120|" + spokeUS + "|Platform"))
		meter("now-more", hour.Add(2*time.Minute), "tokens_in", "litellm", 10)
		Eventually(func() string { return hubMember("tokens_in", hour) }, 3*time.Minute, 5*time.Second).Should(HavePrefix("50|"))
		// Bounded to this run's two hours: the hub keeps an earlier lane's rows of the same agent.
		Expect(hub(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE source = 'member' AND agent = '%s' AND meter = 'tokens_in' AND ts IN (to_timestamp(%d), to_timestamp(%d));`,
			alias, settled.Unix(), hour.Unix()))).To(Equal("2"), "one row per hour")
	})

	It("bills a settled hour a platform-run cluster reported, and not one a third party's reported", func() {
		Eventually(func(g Gomega) {
			g.Expect(billed(g)).To(ContainElements(memberKey("tokens_in", settled), memberKey("a2a_calls", settled)))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
		Expect(hub(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND ts = to_timestamp(%d) AND exported_at IS NULL;`, alias, hour.Unix()))).To(Equal("1"),
			"the current hour waits until it settles")

		By("a third party runs the cluster: what it reports from now on is kept, not billed")
		patchRecord(`{"spec":{"operator":"ThirdParty"}}`)
		meter("older", older.Add(5*time.Minute), "tokens_in", "litellm", 7)
		Eventually(func() string { return hubMember("tokens_in", older) }, 3*time.Minute, 5*time.Second).Should(Equal("7|" + spokeUS + "|ThirdParty"))
		Eventually(func() string {
			return hub(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND ts = to_timestamp(%d) AND exported_at IS NOT NULL;`, alias, older.Unix()))
		}, 3*time.Minute, 10*time.Second).Should(Equal("1"), "the exporter decided the row")
		Consistently(func(g Gomega) {
			g.Expect(billed(g)).NotTo(ContainElement(memberKey("tokens_in", older)))
		}, 30*time.Second, 10*time.Second).Should(Succeed())
	})

	It("keeps the usage once the agent is withdrawn", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Expect(hubMember("tokens_in", settled)).To(Equal("120|" + spokeUS + "|Platform"))
		Expect(hubMember("tokens_in", hour)).To(HavePrefix("50|"))
	})
})
