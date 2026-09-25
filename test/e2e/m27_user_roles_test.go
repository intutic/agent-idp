//go:build e2e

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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M27: the user-facing roles the chart ships. A ServiceAccount bound to an aggregate
// ClusterRole gets exactly its tier across every platform.agentidp.io kind — including the
// seven kinds that had no roles before (AgentCard, AgentWorkflow, ApprovalPolicy,
// ApprovalRequest, MemoryBinding, MemoryClass, TelemetryPolicy) — and nothing outside the
// group. Checked with `kubectl auth can-i --as`, so what is asserted is the API server's own
// answer after aggregation, not the rendered YAML (hack/check-user-roles.py covers that).
var _ = Describe("M27: user roles (agentidp-viewer / agentidp-editor / agentidp-admin aggregate every kind's scaffolded roles)", Ordered, func() {
	const (
		testNamespace = "e2e-m27-roles"
		viewerSA      = "m27-viewer"
		editorSA      = "m27-editor"
		adminSA       = "m27-admin"
		unboundSA     = "m27-unbound"
	)

	// canI asks the API server whether sa may do verb on resource (optionally namespaced).
	// "<plural>/status" means the status subresource (kubectl's own TYPE/NAME syntax would
	// read it as a resource name, so it goes through --subresource). kubectl warns on stderr
	// when a cluster-scoped kind is asked without -n and utils.Run captures both streams, so
	// the answer is the last line.
	canI := func(sa, verb, resource string, namespaced bool) bool {
		args := []string{"auth", "can-i", verb}
		if plural, sub, ok := strings.Cut(resource, "/"); ok {
			args = append(args, plural, "--subresource="+sub)
		} else {
			args = append(args, resource)
		}
		args = append(args, "--as", fmt.Sprintf("system:serviceaccount:%s:%s", testNamespace, sa))
		if namespaced {
			args = append(args, "-n", testNamespace)
		}
		out, _ := utils.Run(exec.Command("kubectl", args...))
		lines := strings.Fields(out)
		return len(lines) > 0 && lines[len(lines)-1] == "yes"
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		for _, sa := range []string{viewerSA, editorSA, adminSA, unboundSA} {
			_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "create", "serviceaccount", sa))
			Expect(err).NotTo(HaveOccurred())
		}
		for sa, role := range map[string]string{viewerSA: "agentidp-viewer", editorSA: "agentidp-editor", adminSA: "agentidp-admin"} {
			_, err := utils.Run(exec.Command("kubectl", "create", "clusterrolebinding", "e2e-m27-"+sa,
				"--clusterrole="+role, "--serviceaccount="+testNamespace+":"+sa))
			Expect(err).NotTo(HaveOccurred())
		}
	})

	AfterAll(func() {
		for _, sa := range []string{viewerSA, editorSA, adminSA} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "clusterrolebinding", "e2e-m27-"+sa, "--ignore-not-found"))
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	It("aggregates every kind's roles: the API server fills agentidp-viewer with all nineteen resources", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "clusterrole", "agentidp-viewer", "-o", "jsonpath={.rules[*].resources[*]}"))
			g.Expect(err).NotTo(HaveOccurred())
			for _, plural := range []string{"agentcards", "agentsessions", "agentworkflows", "approvalpolicies", "approvalrequests",
				"guardrailpolicies", "managedagents", "memorybindings", "memoryclasses", "modelartifacts", "modelbuilds", "modelpools",
				"modelroutes", "pipelinebindings", "providerpolicies", "telemetrypolicies", "tenants", "toolbindings", "workspaces"} {
				g.Expect(strings.Fields(out)).To(ContainElement(plural), "agentidp-viewer lacks %s", plural)
			}
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	It("answers each tier's can-i exactly: viewer reads, editor writes, admin does everything, unbound nothing", func() {
		// The aggregation controller fills the rules asynchronously; wait for the first
		// positive answer before asserting the negatives.
		Eventually(func() bool { return canI(viewerSA, "list", "managedagents", true) }, 60*time.Second, 2*time.Second).Should(BeTrue())

		By("viewer: read-only across the group, including the kinds that had no roles before")
		Expect(canI(viewerSA, "get", "approvalrequests/status", true)).To(BeTrue())
		Expect(canI(viewerSA, "watch", "telemetrypolicies", true)).To(BeTrue())
		Expect(canI(viewerSA, "list", "memoryclasses", false)).To(BeTrue(), "cluster-scoped kinds too")
		Expect(canI(viewerSA, "create", "managedagents", true)).To(BeFalse())
		Expect(canI(viewerSA, "delete", "agentworkflows", true)).To(BeFalse())
		Expect(canI(viewerSA, "update", "approvalrequests/status", true)).To(BeFalse(), "deciding an approval is the approver Role's, not the viewer's")

		By("editor: create/update/delete, but no RBAC and nothing outside the group")
		Expect(canI(editorSA, "create", "managedagents", true)).To(BeTrue())
		Expect(canI(editorSA, "delete", "memorybindings", true)).To(BeTrue())
		Expect(canI(editorSA, "patch", "tenants", false)).To(BeTrue())
		Expect(canI(editorSA, "update", "approvalrequests/status", true)).To(BeFalse())
		Expect(canI(editorSA, "create", "rolebindings", true)).To(BeFalse())
		Expect(canI(editorSA, "list", "pods", true)).To(BeFalse())

		By("admin: everything in the group, still nothing outside it")
		Expect(canI(adminSA, "deletecollection", "agentcards", true)).To(BeTrue())
		Expect(canI(adminSA, "update", "approvalrequests/status", true)).To(BeFalse(), "the admin tier's '*' is on the resource, status stays get")
		Expect(canI(adminSA, "list", "secrets", true)).To(BeFalse())

		By("unbound: nothing")
		Expect(canI(unboundSA, "list", "managedagents", true)).To(BeFalse())
	})
})
