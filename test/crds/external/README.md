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
| M4 | kagent (`kagent.dev/v1alpha2`: Agent, ModelConfig) — the kagent 0.10.x path, gated behind `KAGENT_API_VERSION=v1alpha2` since 2026-09-24 | v0.10.1 |
| M13 | kagent (`kagent.dev/v1alpha2`: RemoteMCPServer) — vendored as `kagent-remotemcpservers.yaml`; `MCPServer` (kmcp, `kagent.dev/v1alpha1`) deliberately NOT vendored yet — its CRD schema is enormous (~5,400 lines) and ToolBindingReconciler only does an existence check against it in M13, with no fixture requiring the full schema installed | v0.10.1 |
| M5 | agent-sandbox (`agents.x-k8s.io/v1beta1`: Sandbox; `extensions.agents.x-k8s.io/v1beta1`: SandboxTemplate, SandboxWarmPool, SandboxClaim) | v0.5.5 |
| M8 | KubeRay (`ray.io/v1`: RayService) — vendored as `kuberay-rayservices.yaml` | v1.6.2 |
| M10a | Argo Workflows (`argoproj.io/v1alpha1`: Workflow, WorkflowTemplate, ClusterWorkflowTemplate) | v4.1.1 |
| M12e | Kueue (`kueue.x-k8s.io/v1beta2`: ClusterQueue, LocalQueue, ResourceFlavor) — TenantReconciler builds/applies ClusterQueue and LocalQueue; no Volcano CRDs vendored here since the operator never creates Volcano objects itself (a Helm-created Queue only, see charts/agent-idp/templates/volcano/) | v0.19.1 |
| M15 | agentgateway (`agentgateway.dev/v1alpha1`: AgentgatewayBackend) — vendored as `agentgateway-agentgatewaybackends.yaml`; AgentgatewayModel/Parameters/Policy deliberately NOT vendored yet, no adapter code builds them. Gateway API (`gateway.networking.k8s.io/v1`: HTTPRoute) — vendored as `gatewayapi-httproutes.yaml`; Gateway/GatewayClass NOT vendored since GatewayReconciler never creates those itself (a chart-created Gateway only, see charts/agent-idp/templates/agentgateway/) | agentgateway 1.4.1, Gateway API v1.6.1 |
| M23 | Open Cluster Management (`work.open-cluster-management.io/v1`: ManifestWork; `cluster.open-cluster-management.io/v1beta1`: Placement, PlacementDecision; `cluster.open-cluster-management.io/v1beta2`: ManagedClusterSetBinding) — vendored as `ocm-*.yaml` from `open-cluster-management.io/api@v1.3.0` (the api version OCM v1.3.1 pins in its go.mod) for ManagedAgentReconciler's fleet placement; ManagedCluster NOT vendored, the operator never reads or writes it | OCM v1.3.1 |
| M23b | Open Cluster Management (`cluster.open-cluster-management.io/v1alpha1`: ClusterClaim) — vendored as `ocm-clusterclaims.yaml` from the same `open-cluster-management.io/api@v1.3.0` pin, for the ManagedAgent webhook's cluster-isolation rule, which reads THIS cluster's `tenant.agentidp.io` claim (`pkg/fleet.LocalTenantClaim`) to admit a reserved spoke's own copy of a cluster-isolated tenant's agent; the webhook envtest suite installs only this file, not the whole directory | OCM v1.3.1 |
| M21 | agentgateway (`agentgateway.dev/v1alpha1`: AgentgatewayPolicy) — vendored as `agentgateway-agentgatewaypolicies.yaml` for ToolBindingReconciler's credentialSource=spiffe backend-TLS policy; `agentgateway-agentgatewaybackends.yaml` re-vendored at the same pin (bump-by-PR). Both rendered from `oci://cr.agentgateway.dev/charts/agentgateway-crds` | agentgateway 1.5.0 |
| S2 (Workspace onboarding) | Agent Substrate (`ate.dev/v1alpha1`: WorkerPool) — vendored as `substrate-workerpools.yaml`; the Workspace reconciler creates one pool per agent namespace on the kagent 1.0 path (kagent resolves `workerPoolRef` in the AgentTemplate's own namespace). Generated, never hand-edited: `hack/vendor-substrate-crds.sh` | v0.2.0-beta5 (SUBSTRATE_VERSION) |
| Item 3 (kagent v1) | kagent (`kagent.dev/v1alpha3`: AgentTemplate, Harness, ModelProviderConfig) — vendored as `kagent-{agenttemplates,harnesses,modelproviderconfigs}.yaml` for the adapter's v1alpha3 path — the default since 2026-09-24. `kagent-modelconfigs.yaml` and `kagent-remotemcpservers.yaml` are **MERGED multi-version test CRDs** (the 0.10.1 versions, storage `v1alpha2`, plus the 1.0.0-alpha2 `v1alpha3` block with `storage: false`, conversion `None`), because envtest de-duplicates CRDs by name and keeps the last file it reads — two files for one name would silently drop the v1alpha2 schema the gated 0.10.x path is still tested against. Generated, never hand-edited: `hack/vendor-kagent-crds.sh` re-pulls both charts from the two pins | v0.10.1 + v1.0.0-alpha2 |
| M19b (row 6) | Argo Events (`argoproj.io/v1alpha1`: EventBus, EventSource, Sensor) — vendored as `argo-events-{eventbus,eventsources,sensors}.yaml` for PipelineBindingReconciler's event-driven trigger (an EventSource + Sensor per binding in the pipelines namespace; the chart renders the EventBus). Upstream ships these CRDs as `x-kubernetes-preserve-unknown-fields` shells, so envtest checks names and shapes only — the fields `pkg/argoevents` writes were verified live on the pin. Generated, never hand-edited: `hack/vendor-argo-events-crds.sh` | v1.9.11 (ARGO_EVENTS_VERSION) |
| M20c (row 2) | KAITO (`kaito.sh/v1beta1`: RAGEngine, with its served `v1alpha1`) — vendored as `kaito-ragengines.yaml` for `pkg/memory/kaitorag`, which creates one engine per MemoryBinding in the no-compute, local-embedding shape; envtest drives KAITO's `ResourceReady`/`ServiceReady` conditions and the engine's Deployment availability by hand. Generated, never hand-edited: `hack/vendor-kaito-crds.sh` | v0.12.0 (KAITO_VERSION) |

Bump-by-PR: when a pin in `hack/versions.env` changes, re-fetch and replace the
corresponding file(s) here in the same PR — for kagent, run `hack/vendor-kagent-crds.sh`.
