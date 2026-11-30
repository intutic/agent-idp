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
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M62: ModelBuilds on a kubeflow-pipelines PipelineClass. Kubeflow Pipelines runs beside the
// platform's Argo, which runs only Workflows stamped with its instanceID. A build on the class runs
// hack/kfp's stub pipeline as a Kubeflow run whose executor pods carry the tenant's Kueue queue, its
// exports register as ModelArtifacts that verify from the store, an Argo build runs at the same
// time on the platform's controller, and deleting a build terminates its run. Skipped where Kubeflow
// Pipelines is not installed (bootstrap WITH_KFP=1, or hack/kind/install-kfp.sh).
//
// With E2E_KFP_DSPA=<namespace>/<name> it runs against an Open Data Hub Data Science Pipelines
// application instead: the class names the application, the operator calls its kube-rbac-proxy,
// and the test's client uploads through that proxy with its own ServiceAccount's token. There the
// platform's Argo is the only one (Open Data Hub's argoWorkflowsControllers Removed) and runs the
// application's Workflows too, so no instance ID is set.
var _ = Describe("M62: ModelBuilds on a kubeflow-pipelines PipelineClass", Ordered, func() {
	const (
		ns       = "e2e-m62"
		tenant   = "e2e-m62-tenant"
		class    = "e2e-m62-kfp"
		pipeline = "e2e-m62-stub"
		client   = "e2e-m62-kfp-client"
	)
	// The Kubeflow install the test drives: upstream's in kubeflow, or a DSPA's.
	kfNS, apiDeploy := "kubeflow", "ml-pipeline"
	api := "http://ml-pipeline.kubeflow.svc.cluster.local:8888/apis/v2beta1"
	curlAuth := ""
	classTarget := "endpoint: http://ml-pipeline.kubeflow.svc.cluster.local:8888"
	instanceID := "agentidp"
	// The test's client: in kubeflow, whose NetworkPolicy admits only its own pods; beside a DSPA, in
	// the test's namespace, out of the DSPA namespace's Kueue default queue (the proxy admits any
	// namespace's token that its Role allows).
	clientNS := "kubeflow"
	if dspa := os.Getenv("E2E_KFP_DSPA"); dspa != "" {
		dspaNS, dspaName, _ := strings.Cut(dspa, "/")
		kfNS, apiDeploy = dspaNS, "ds-pipeline-"+dspaName
		api = fmt.Sprintf("https://ds-pipeline-%s.%s.svc.cluster.local:8443/apis/v2beta1", dspaName, dspaNS)
		curlAuth = `--cacert /var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt -H "Authorization: Bearer $(cat /var/run/secrets/kubernetes.io/serviceaccount/token)" `
		classTarget = fmt.Sprintf("dataSciencePipelinesApplication: %s\n    namespace: %s", dspaName, dspaNS)
		instanceID = ""
		clientNS = ns
	}
	get := func(namespace, kind, name, jsonpath string) string {
		args := []string{"get", kind, name, "--ignore-not-found", "-o", "jsonpath=" + jsonpath}
		if namespace != "" {
			args = append([]string{"-n", namespace}, args...)
		}
		out, err := utils.Run(exec.Command("kubectl", args...))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}
	// kfp runs a shell command in the client pod, which Kubeflow's API admits (it is in kubeflow).
	kfp := func(stdin, script string) (string, error) {
		cmd := exec.Command("kubectl", "-n", clientNS, "exec", "-i", client, "--", "sh", "-c", script)
		cmd.Stdin = strings.NewReader(stdin)
		return utils.Run(cmd)
	}
	waitPhase := func(kind, name string) string {
		var phase string
		Eventually(func(g Gomega) {
			phase = get(ns, kind, name, "{.status.phase}")
			g.Expect(phase).To(Or(Equal("Ready"), Equal("Failed")))
		}, 8*time.Minute, 5*time.Second).Should(Succeed(), kind+" "+name)
		return phase
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "-n", kfNS, "get", "deployment", apiDeploy)); err != nil {
			Skip("Kubeflow Pipelines is not installed (bootstrap WITH_KFP=1, or hack/kind/install-kfp.sh): " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {quotas: {maxGPUs: 1}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata: {name: %[1]s, namespace: %[1]s}
spec: {tenantRef: %[2]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineClass
metadata: {name: %[3]s}
spec:
  provider: kubeflow-pipelines
  kubeflowPipelines:
    %[6]s
    parameters:
      bucket: models
      object_store_endpoint: http://minio.agentidp-system.svc.cluster.local:9000
      object_store_provider: Minio
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: base, namespace: %[1]s}
spec: {source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}, format: safetensors}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[4]s, namespace: %[7]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: %[4]s, namespace: %[5]s}
rules:
- apiGroups: [datasciencepipelinesapplications.opendatahub.io]
  resources: [datasciencepipelinesapplications/api]
  verbs: [get, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: %[4]s, namespace: %[5]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: %[4]s}
subjects: [{kind: ServiceAccount, name: %[4]s, namespace: %[7]s}]
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[7]s}
spec:
  serviceAccountName: %[4]s
  restartPolicy: Never
  containers: [{name: curl, image: "curlimages/curl:8.10.1", command: ["sh", "-c", "sleep 7200"]}]
`, ns, tenant, class, client, kfNS, classTarget, clientNS))
		_, err = utils.Run(exec.Command("kubectl", "-n", clientNS, "wait", "--for=condition=Ready", "pod/"+client, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		By("uploading hack/kfp's stub pipeline, or a new version of it")
		root, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		spec, err := os.ReadFile(filepath.Join(root, "hack", "kfp", "finetune_stub.yaml"))
		Expect(err).NotTo(HaveOccurred())
		out, err := kfp(string(spec), fmt.Sprintf(`set -e
cat > /tmp/p.yaml
id=$(curl -sS %[3]s%[1]s/pipelines/names/%[2]s | sed -n 's/.*"pipeline_id":"\([^"]*\)".*/\1/p')
if [ -z "$id" ]; then
  curl -sSf %[3]s-F uploadfile=@/tmp/p.yaml "%[1]s/pipelines/upload?name=%[2]s"
else
  curl -sSf %[3]s-F uploadfile=@/tmp/p.yaml "%[1]s/pipelines/upload_version?pipelineid=$id&name=v$(date +%%s)"
fi`, api, pipeline, curlAuth))
		Expect(err).NotTo(HaveOccurred(), out)

		Eventually(func(g Gomega) {
			g.Expect(get("", "pipelineclass", class, `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
			g.Expect(get(kfNS, "localqueues.kueue.x-k8s.io", "tenant-"+tenant, "{.spec.clusterQueue}")).NotTo(BeEmpty(),
				"the tenant's LocalQueue is made in Kubeflow's namespace")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		Expect(waitPhase("modelartifact", "base")).To(Equal("Ready"))
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelbuilds,modelartifacts", "-o", "yaml"))
			wf, _ := utils.Run(exec.Command("kubectl", "-n", kfNS, "get", "workflows,pods", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nkubeflow:\n%s\n", out, wf)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", clientNS, "delete", "pod,serviceaccount", client, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", kfNS, "delete", "role,rolebinding", client, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pipelineclass", class, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "delete", "workflows",
			"-l", "platform.agentidp.io/owner-namespace="+ns, "--ignore-not-found"))
	})

	build := func(name, pipelineRef, className string, exports int) string {
		classLine := ""
		if className != "" {
			classLine = "\n  pipelineClassName: " + className
		}
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: %s, namespace: %s}
spec:
  method: unsloth-qlora
  base: {artifactRef: base}
  exports: [%s]
  pipelineRef: %s%s
`, name, ns, strings.TrimSuffix(strings.Repeat("{format: lora, target: vllm-dynamic-lora}, ", exports), ", "), pipelineRef, classLine)
	}

	It("runs a Kubeflow build and an Argo build at once, each on its own controller, and registers the Kubeflow build's exports", func() {
		applyManifestM15(build("on-kubeflow", pipeline, class, 2) + "---" + build("on-argo", "aidp-finetune-export-publish", "", 1))

		Expect(waitPhase("modelbuild", "on-kubeflow")).To(Equal("Ready"))
		Expect(waitPhase("modelbuild", "on-argo")).To(Equal("Ready"))
		Expect(get(ns, "modelbuild", "on-kubeflow", "{.status.exportedArtifactRefs}")).To(Equal(`["on-kubeflow-export-0","on-kubeflow-export-1"]`))
		for _, a := range []string{"on-kubeflow-export-0", "on-kubeflow-export-1"} {
			Expect(waitPhase("modelartifact", a)).To(Equal("Ready"), "verified from the objects the Kubeflow run wrote")
			Expect(get(ns, "modelartifact", a, `{.status.conditions[?(@.type=="Verified")].reason}`)).To(Equal("TrustOnFirstUse"))
		}

		By("the Kubeflow run is the build's, and its executor carried the tenant's queue")
		runID := get(ns, "modelbuild", "on-kubeflow", "{.status.workflowRef}")
		Expect(runID).NotTo(BeEmpty())
		out, err := utils.Run(exec.Command("kubectl", "-n", kfNS, "get", "pods", "-l", "kueue.x-k8s.io/queue-name=tenant-"+tenant,
			"-o", "jsonpath={.items[*].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("system-container-impl"), "the executor pod, admitted by Kueue in kubeflow")

		By("each Argo controller ran only its own Workflow, or the one controller ran both")
		argoWF := get(ns, "modelbuild", "on-argo", "{.status.workflowRef}")
		Expect(get("agentidp-pipelines", "workflow", argoWF, `{.metadata.labels.workflows\.argoproj\.io/controller-instanceid}`)).To(Equal(instanceID))
		kfWF, err := utils.Run(exec.Command("kubectl", "-n", kfNS, "get", "workflows", "-l", "pipeline/runid="+runID,
			"-o", `jsonpath={.items[0].metadata.labels.workflows\.argoproj\.io/controller-instanceid}|{.items[0].status.phase}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(kfWF).To(Equal("|Succeeded"), "Kubeflow's Workflow has no instanceID: beside the platform's stamped one, the platform's controller never ran it")
	})

	It("terminates a build's Kubeflow run when the build is deleted", func() {
		applyManifestM15(build("cancelled", pipeline, class, 1))
		var runID string
		Eventually(func(g Gomega) {
			runID = get(ns, "modelbuild", "cancelled", "{.status.workflowRef}")
			g.Expect(runID).NotTo(BeEmpty())
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelbuild", "cancelled", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := kfp("", fmt.Sprintf("curl -sSf %s%s/runs/%s", curlAuth, api, runID))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Or(ContainSubstring(`"state":"CANCELED"`), ContainSubstring(`"state":"CANCELING"`)))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
