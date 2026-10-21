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
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// kagentAPIVersion reports which kagent API the cluster serves — "v1alpha3" (kagent 1.0 on
// Agent Substrate, the default since 2026-09-24) or "v1alpha2" (kagent 0.10.x, the gated
// fallback). Read once: kagent 0.10.x serves remotemcpservers.kagent.dev at v1alpha2, kagent 1.0
// serves api.kagent.dev (the group since 1.0.0-alpha5), so specs can render the right apiVersion
// and read the right objects.
var kagentAPIVersion = sync.OnceValue(func() string {
	out, err := utils.Run(exec.Command("kubectl", "get", "crd", "remotemcpservers.kagent.dev", "-o",
		`jsonpath={.spec.versions[?(@.storage==true)].name}`))
	if err != nil || strings.TrimSpace(out) == "" {
		return "v1alpha3"
	}
	return strings.TrimSpace(out)
})

// kagentIsV1alpha2 is true on the kagent 0.10.x lane.
func kagentIsV1alpha2() bool { return kagentAPIVersion() == "v1alpha2" }

// kagentGroup is the CRD group of the kagent release on the cluster: kagent.dev for 0.10.x,
// api.kagent.dev for 1.0.
func kagentGroup() string {
	if kagentIsV1alpha2() {
		return "kagent.dev"
	}
	return "api.kagent.dev"
}

// kagentGroupVersion is the apiVersion of the kagent release on the cluster, e.g.
// api.kagent.dev/v1alpha3 on kagent 1.0.
func kagentGroupVersion() string { return kagentGroup() + "/" + kagentAPIVersion() }

// kagentKind is a kagent resource's kubectl name on this cluster's release, e.g.
// kagentKind("remotemcpservers") = "remotemcpservers.api.kagent.dev" on kagent 1.0.
func kagentKind(plural string) string { return plural + "." + kagentGroup() }

// kagentCallerNamespace is the namespace an agent's model/tool traffic really leaves from: kagent
// 0.10.x calls out of its per-agent pod in "kagent"; kagent 1.0 actors call through Substrate's
// egress gateway in ate-system. Probe pods that stand in for "the real caller" belong there.
func kagentCallerNamespace() string {
	if kagentIsV1alpha2() {
		return "kagent"
	}
	return "ate-system"
}

// sharedKagentTenant is the Tenant every suite without a tenant of its own binds its namespace
// to, so the ManagedAgent webhook infers spec.tenantRef from the one Workspace in the namespace.
const sharedKagentTenant = "e2e-kagent"

// onboardNamespaceForKagent binds namespace to tenant through a Workspace and waits for the
// operator to onboard it — on kagent 1.0 that is the namespace's Substrate WorkerPool and its
// credential-policy entry, without which a Declarative agent never reaches AgentReady.
// tenant "" uses sharedKagentTenant. The Tenant is created with an empty spec when absent, for
// any name: a Workspace stays TenantNotFound until its Tenant exists, and suites that shape
// their own Tenant do so with `kubectl apply` in a later spec, which overwrites this stub. No-op
// on the kagent 0.10.x lane beyond the Workspace itself, which is cheap and keeps the two lanes'
// object graphs identical.
//
// A Workspace also makes the namespace a tenant namespace to the chart's Kyverno baseline, which
// generates a default-deny NetworkPolicy there (charts/agent-idp/templates/kyverno/policies.yaml).
// Agent pods bring their own pinholes (the Substrate pool's policies, a sandbox template's
// embedded rules); the suites' probe pods (curl, OTLP sinks) do not, so the same pinholes a
// tenant would grant its own client workloads are applied here for every pod that is NOT an
// agent runtime — DNS, the release namespace (gateway, LiteLLM, mockllm) and the namespace
// itself. Substrate workers, sandbox pods, model-pool replicas and their endpoint pickers are
// excluded by label so their isolation stays exactly what the operator gives them.
//
// Teardown: an onboarded namespace takes ~100 s to disappear (Substrate's worker Deployment
// carries a 3600 s termination grace; the worker exits on its own well before that), so the
// suites delete their namespaces with --wait=false — a dozen blocking deletes were a third of
// the fast lane. Namespace names are unique per suite, so a Terminating namespace never
// collides within one lane; an immediate rerun of the same suite can.
func onboardNamespaceForKagent(namespace, tenant string) {
	if tenant == "" {
		tenant = sharedKagentTenant
	}
	if _, err := utils.Run(exec.Command("kubectl", "get", "tenant", tenant)); err != nil {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec: {}
`, tenant))
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata:
  name: default
  namespace: %s
spec:
  tenantRef: %s
`, namespace, tenant))
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
	pinholes := exec.Command("kubectl", "apply", "-f", "-")
	pinholes.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: e2e-probe-pinholes
  namespace: %s
spec:
  podSelector:
    matchExpressions:
    - {key: ate.dev/worker-pool, operator: DoesNotExist}
    - {key: agents.x-k8s.io/created-by, operator: DoesNotExist}
    - {key: platform.agentidp.io/model-pool, operator: DoesNotExist}
    - {key: platform.agentidp.io/endpoint-picker, operator: DoesNotExist}
  policyTypes: [Ingress, Egress]
  ingress:
  - from:
    - podSelector: {}
  egress:
  - to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}
    ports:
    - {protocol: UDP, port: 53}
    - {protocol: TCP, port: 53}
  - to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: agentidp-system}}
    - podSelector: {}
`, namespace))
	_, err = utils.Run(pinholes)
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "workspace", "default", "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}`))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(HavePrefix("True|"), "Workspace %s/default not onboarded yet: %s", namespace, out)
	}, 5*time.Minute, 5*time.Second).Should(Succeed())
}

// e2eImage is one of this project's images as the cluster under test can pull it:
// ghcr.io/intutic/<name>:dev on kind (loaded by hack/kind/bootstrap.sh), or the lane registry's
// copy on GKE — hack/kind/bootstrap.sh TARGET=gke pushes them to E2E_IMAGE_REGISTRY:E2E_IMAGE_TAG
// (the same IMAGE_REGISTRY/IMAGE_TAG the lane was bootstrapped with).
func e2eImage(name string) string {
	registry, tag := os.Getenv("E2E_IMAGE_REGISTRY"), os.Getenv("E2E_IMAGE_TAG")
	if registry == "" {
		registry = "ghcr.io/intutic"
	}
	if tag == "" {
		tag = "dev"
	}
	return registry + "/" + name + ":" + tag
}
