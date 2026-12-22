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
// with prices where the lane has OpenCost, and puts the operator's settings back afterwards.
func enableEfficiencyM68(idle, sizing time.Duration) (priced bool) {
	GinkgoHelper()
	const names = "EFFICIENCY_ENABLED EFFICIENCY_INTERVAL EFFICIENCY_IDLE_WINDOW EFFICIENCY_SIZING_WINDOW COST_PROVIDER COST_ADDRESS"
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
	var before []string
	for name := range strings.FieldsSeq(names) {
		value, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deployment/agentidp-controller-manager", "-o",
			fmt.Sprintf(`jsonpath={range .spec.template.spec.containers[?(@.name=="manager")].env[?(@.name==%q)]}={.value}{end}`, name)))
		Expect(err).NotTo(HaveOccurred())
		if value = strings.TrimSpace(value); value == "" {
			value = "-"
		}
		before = append(before, name+value)
	}
	DeferCleanup(func() { set(before) })

	env := []string{"EFFICIENCY_ENABLED=true", fmt.Sprintf("EFFICIENCY_INTERVAL=%s", efficiencyIntervalM68),
		fmt.Sprintf("EFFICIENCY_IDLE_WINDOW=%s", idle), fmt.Sprintf("EFFICIENCY_SIZING_WINDOW=%s", sizing)}
	if _, err := utils.Run(exec.Command("kubectl", "get", "ns", "opencost")); err == nil {
		priced = true
		env = append(env, "COST_PROVIDER=opencost", "COST_ADDRESS=http://opencost.opencost.svc:9003")
	}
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
