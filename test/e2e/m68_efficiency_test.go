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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

const efficiencyIntervalM68 = 30 * time.Second

// enableEfficiencyM68 turns the efficiency reports on for the caller's specs, with short windows and
// with prices where the lane has OpenCost, and puts the operator's settings back afterwards. more is
// other settings of the operator, as NAME=value.
func enableEfficiencyM68(idle, sizing time.Duration, more ...string) (priced bool) {
	GinkgoHelper()
	operator := []string{"-n", "agentidp-system", "deployment/agentidp-controller-manager"}
	set := func(env []string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", append([]string{"set", "env", "-c", "manager"}, append(operator, env...)...)...))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", append([]string{"rollout", "status", "--timeout=240s"}, operator...)...))
		Expect(err).NotTo(HaveOccurred())
		// The API server can still send the next object to the old pod's webhook, and wait 10s for it.
		Eventually(func() error {
			cmd := exec.Command("kubectl", "create", "--dry-run=server", "-f", "-")
			cmd.Stdin = strings.NewReader(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: m68-webhook-probe, namespace: default}
spec:
  harness: {type: Declarative, systemMessage: "You answer."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m68-key}
`)
			_, err := utils.Run(cmd)
			return err
		}, 2*time.Minute, time.Second).Should(Succeed())
	}
	env := append([]string{"EFFICIENCY_ENABLED=true", fmt.Sprintf("EFFICIENCY_INTERVAL=%s", efficiencyIntervalM68),
		fmt.Sprintf("EFFICIENCY_IDLE_WINDOW=%s", idle), fmt.Sprintf("EFFICIENCY_SIZING_WINDOW=%s", sizing)}, more...)
	if _, err := utils.Run(exec.Command("kubectl", "get", "ns", "opencost")); err == nil {
		priced = true
		env = append(env, "COST_PROVIDER=opencost", "COST_ADDRESS=http://opencost.opencost.svc:9003")
	}
	var before []string
	for _, setting := range env {
		name, _, _ := strings.Cut(setting, "=")
		value, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deployment/agentidp-controller-manager", "-o",
			fmt.Sprintf(`jsonpath={range .spec.template.spec.containers[?(@.name=="manager")].env[?(@.name==%q)]}={.value}{end}`, name)))
		Expect(err).NotTo(HaveOccurred())
		if value = strings.TrimSpace(value); value == "" {
			value = "-"
		}
		before = append(before, name+value)
	}
	DeferCleanup(func() { set(before) })
	set(env)
	return priced
}

// efficiencyReportM68 is a report as it is now, empty while there is none.
func efficiencyReportM68(g Gomega, namespace, name string) platformv1beta1.EfficiencyReport {
	var r platformv1beta1.EfficiencyReport
	out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "efficiencyreport", name, "--ignore-not-found", "-o", "json"))
	g.Expect(err).NotTo(HaveOccurred())
	if strings.TrimSpace(out) != "" {
		g.Expect(json.Unmarshal([]byte(out), &r)).To(Succeed())
	}
	return r
}

// findingM68 is r's finding of a type, nil when it has none.
func findingM68(r platformv1beta1.EfficiencyReport, finding platformv1beta1.EfficiencyFindingType) *platformv1beta1.EfficiencyFinding {
	for i := range r.Status.Findings {
		if r.Status.Findings[i].Type == finding {
			return &r.Status.Findings[i]
		}
	}
	return nil
}

// evaluatedM68 is r's Evaluated condition, as status/reason.
func evaluatedM68(r platformv1beta1.EfficiencyReport) string {
	c := meta.FindStatusCondition(r.Status.Conditions, platformv1beta1.ConditionEvaluated)
	if c == nil {
		return ""
	}
	return string(c.Status) + "/" + c.Reason
}

// M68: the efficiency reports on a live cluster, with windows of minutes. An agent keeps its sandbox
// running and is never called: its report first says that it is too early to judge, then recommends
// that the sandbox is suspended when idle, not replaced, and the finding goes once the report's own
// patch is applied. The console's API lists the report, priced where the lane has OpenCost. The hours
// come from the operator's own meter and the activity from the usage store, so the spec needs no
// Prometheus.
var _ = Describe("M68: Efficiency recommendations (an idle sandboxed agent is told to suspend its sandbox, and the finding goes when its patch is applied)", Ordered, func() {
	const (
		ns           = "e2e-m68"
		agent        = "idler"
		report       = "managedagent-" + agent
		curlPod      = "e2e-m68-curl"
		sizingWindow = 7 * time.Minute
	)
	var priced bool

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		})
		priced = enableEfficiencyM68(2*time.Minute, sizingWindow)
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m68-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
# A sandbox that requests nothing has no price: gVisor reports no usage per container.
apiVersion: v1
kind: LimitRange
metadata: {name: m68-requests, namespace: %[1]s}
spec: {limits: [{type: Container, defaultRequest: {cpu: 100m, memory: 64Mi}}]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  harness: {type: Custom, image: "ghcr.io/intutic/harness-echo:dev", systemMessage: "You wait."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m68-key}
  guardrails: {dlp: none}
  sandbox: {enabled: true}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: m68-viewer, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m68-viewer, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-viewer}
subjects:
- {kind: ServiceAccount, name: m68-viewer, namespace: %[1]s}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, ns, agent, curlPod))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,efficiencyreports,sandboxclaims", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator log tail:\n%s\n", out)
		}
	})

	It("waits for the sizing window before it judges the agent, then recommends suspending its sandbox after 15 idle minutes", func() {
		By("the first report says that it is too early")
		Eventually(func(g Gomega) {
			g.Expect(evaluatedM68(efficiencyReportM68(g, ns, report))).To(Equal("False/WindowNotElapsed"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("the agent is Ready")
		var created, ready time.Time
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agent, "-o",
				`jsonpath={.metadata.creationTimestamp}{range .status.conditions[?(@.type=="Ready")]} {.status} {.lastTransitionTime}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			since, at, isReady := strings.Cut(strings.TrimSpace(out), " True ")
			g.Expect(isReady).To(BeTrue(), out)
			created, err = time.Parse(time.RFC3339, since)
			g.Expect(err).NotTo(HaveOccurred())
			ready, err = time.Parse(time.RFC3339, at)
			g.Expect(err).NotTo(HaveOccurred())
		}, 5*time.Minute, 5*time.Second).Should(Succeed())

		By("the finding comes when the agent has worked for the sizing window, and not before")
		var found *platformv1beta1.EfficiencyFinding
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			found = findingM68(r, platformv1beta1.FindingIdleSandboxTime)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
		}, time.Until(ready.Add(sizingWindow+2*efficiencyIntervalM68)), 5*time.Second).Should(Succeed())
		Expect(time.Since(created)).To(BeNumerically(">=", sizingWindow))
		Expect(found.Patch).To(MatchJSON(`{"spec":{"sandbox":{"hibernation":"Suspend","ttlSeconds":900}}}`))
		Expect(found.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "activeHours", Value: "0.0"}))
	})

	It("lists the report on the API, priced where the lane has a cost source", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		token, err := utils.Run(exec.Command("kubectl", "-n", ns, "create", "token", "m68-viewer", "--duration=10m"))
		Expect(err).NotTo(HaveOccurred())
		// The token goes in on standard input: utils.Run logs every command line.
		cmd := exec.Command("kubectl", "-n", ns, "exec", "-i", curlPod, "--", "curl", "-sS", "-k", "-m", "20", "-H", "@-",
			"https://agentidp-api.agentidp-system.svc.cluster.local:8091/api/v1/efficiency?namespace="+ns)
		cmd.Stdin = strings.NewReader("Authorization: Bearer " + strings.TrimSpace(token))
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		var list struct {
			Reports []struct {
				Name, CostSource, MonthlyCost string
				Target                        platformv1beta1.EfficiencyTargetRef
				Evaluated                     bool
				Findings                      []platformv1beta1.EfficiencyFinding
			}
		}
		Expect(json.Unmarshal([]byte(out), &list)).To(Succeed(), out)
		Expect(list.Reports).To(HaveLen(1), out)
		got := list.Reports[0]
		Expect(got.Name).To(Equal(report))
		Expect(got.Target).To(Equal(platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ns, Name: agent}))
		Expect(got.Evaluated).To(BeTrue())
		Expect(got.Findings).To(ContainElement(HaveField("Type", platformv1beta1.FindingIdleSandboxTime)))
		if priced {
			Expect(got.CostSource).To(Equal("OpenCost"))
			Expect(got.MonthlyCost).NotTo(BeEmpty())
		} else {
			Expect(got.CostSource).To(Equal("None"))
			Expect(got.MonthlyCost).To(BeEmpty())
		}
	})

	It("drops the finding once the report's patch is applied", func() {
		found := findingM68(efficiencyReportM68(Default, ns, report), platformv1beta1.FindingIdleSandboxTime)
		Expect(found).NotTo(BeNil())
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "patch", "managedagent", agent, "--type", "merge", "-p", found.Patch))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			g.Expect(findingM68(r, platformv1beta1.FindingIdleSandboxTime)).To(BeNil())
			g.Expect(evaluatedM68(r)).To(HavePrefix("True/"), "judged, and found well")
		}, 2*efficiencyIntervalM68, 5*time.Second).Should(Succeed())
	})
})
