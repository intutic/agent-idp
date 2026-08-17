# Vendored upstream CRDs

This directory holds pinned upstream CRD YAML for envtest — installed alongside our own
`config/crd/bases` in `internal/controller/suite_test.go`'s `envtest.Environment{CRDDirectoryPaths: [...]}`
so controllers that build/SSA-apply third-party objects (kagent Agent/ModelConfig,
agent-sandbox Sandbox/SandboxTemplate/SandboxWarmPool/SandboxClaim, KubeRay RayService, Argo
Workflow) can be tested against a real API server without a live upstream cluster.

Each milestone vendors the CRDs it actually builds against, pinned to the version in
`hack/versions.env`, rather than vendoring everything speculatively up front — a CRD YAML
with no adapter code exercising it can't be verified as complete or correct.

| Milestone | Upstream | Pin |
|---|---|---|
| M4 | kagent (`kagent.dev/v1alpha2`: Agent, ModelConfig) | v0.9.12 |
| M5 | agent-sandbox (`agents.x-k8s.io/v1beta1`: Sandbox; `extensions.agents.x-k8s.io/v1beta1`: SandboxTemplate, SandboxWarmPool, SandboxClaim) | v0.5.5 |
| M8 | KubeRay (`ray.io/v1`: RayService) — vendored as `kuberay-rayservices.yaml` | v1.6.2 |
| M10a | Argo Workflows (`argoproj.io/v1alpha1`: Workflow, WorkflowTemplate, ClusterWorkflowTemplate) | v4.1.1 |
| M12e | Kueue (`kueue.x-k8s.io/v1beta2`: ClusterQueue, LocalQueue, ResourceFlavor) — TenantReconciler builds/applies ClusterQueue and LocalQueue; no Volcano CRDs vendored here since the operator never creates Volcano objects itself (a Helm-created Queue only, see charts/agent-idp/templates/volcano/) | v0.19.1 |

Bump-by-PR: when a pin in `hack/versions.env` changes, re-fetch and replace the
corresponding file(s) here in the same PR.
