# agent-idp

Helm chart for Agent-IDP — a Kubernetes-native platform for deploying, sandboxing, and
governing AI agents.

## Scope

This chart consolidates every component this project deploys **itself**:

- the operator (controller-manager), its RBAC, and admission webhooks
- all 12 CRDs (`crds/`)
- LiteLLM + its dedicated Postgres (provider routing)
- the metering pipeline: usage-postgres, `cmd/usage-ingest`, an OTel Collector
- MinIO (dev-only object store) + its bucket bootstrap
- both Argo `ClusterWorkflowTemplate`s (model onboarding, fine-tune export-publish) and the
  `agentidp-pipelines` namespace + executor RBAC they run in
- the shared sandbox warm pool (`pool-standard`) and an optional dummy `gvisor`
  `RuntimeClass` for clusters without real gVisor
- the `mockllm`/`harness-echo` test doubles (gated off by default — see `devMode` below)
- a default `GuardrailPolicy` named `default-guardrails`, matching the name the
  `ManagedAgent` admission webhook defaults `spec.guardrails.policyRef` to when unset

It does **not** install the genuine third-party upstreams the operator depends on: Cilium,
cert-manager, kagent, agent-sandbox, the KubeRay operator, or Argo Workflows itself. Those
remain documented prerequisites — see `hack/kind/bootstrap.sh` for the exact commands and
version pins (`hack/versions.env`) this project develops and tests against.

## Install

```bash
# Prerequisites (see hack/kind/bootstrap.sh for exact versions): cert-manager, and if
# spec.serving.mode: RayService or Argo-backed pipelines are used, KubeRay operator and
# Argo Workflows respectively.
kubectl apply -f charts/agent-idp/crds/
helm upgrade --install agentidp charts/agent-idp -n agentidp-system --create-namespace
```

For a kind/dev/e2e cluster, use `-f charts/agent-idp/dev-values.yaml` — it turns on
`devMode` and `testDoubles`, which a real install must leave off (see `values.yaml`'s
comments on both).

### CRD upgrades

Helm's `crds/` directory installs once, on a release's first `helm install`, and is
**never** touched by `helm upgrade` — a real Helm limitation, not a bug in this chart. Run
`kubectl apply -f charts/agent-idp/crds/` before every `helm upgrade` to pick up schema
changes (this is what `hack/kind/bootstrap.sh` does). `make helm-sync` regenerates
`crds/` from `config/crd/bases/` (which `make manifests` derives from the
`+kubebuilder:rbac`/CRD markers in `api/v1alpha1/*.go`) — run it after any API type change,
before committing.

## Known scope boundaries (M11)

Documented here rather than silently glossed over:

- **Kyverno baseline policies** (PSS enforcement, `runtimeClassName` requirements on
  sandbox pods, generate-rule default-deny NetworkPolicy) are not implemented by this
  chart. The plan's M11 scope included them; they didn't make this pass.
- **The Argo `artifactRepository` integration** (pointing Argo's own
  `workflow-controller-configmap`, in Argo's own namespace, at this chart's MinIO) is
  deliberately left out of the chart itself — see `values.yaml`'s `minio.bucket` comment
  for why reaching into another release's namespace from a Helm hook was judged a worse
  tradeoff than a documented day-2 step. `hack/kind/bootstrap.sh` does this imperatively
  for dev/e2e; a production install pointing at a pre-existing Argo needs the equivalent
  one-time `kubectl patch` + credential `Secret`.
- **`default-guardrails` only reaches this chart's own release namespace.**
  `GuardrailPolicy` is namespaced, so a tenant namespace elsewhere still needs its own copy.
- **`deploymentMode: appliance`** only enforces one thing today (`values.schema.json`
  rejects `devMode: true` alongside it) — the plan's fuller appliance-mode behavior
  (PRC-jurisdiction provider entries hard-omitted from LiteLLM's config, offline licensing
  forced) is enforced at runtime by `ProviderPolicy`/routersync already, independent of this
  chart, and wasn't duplicated here to avoid a second, driftable copy of that provider list.
- **NetworkPolicy** (`config/network-policy/`, D8's Cilium/standard-CNI profile split) isn't
  wired into this chart yet — `networkPolicy.enabled` exists in `values.yaml` as the
  landing spot for that follow-up but currently does nothing.
- **The 2-CNI-lane e2e matrix, chaos/soak testing, and Kyverno CI enforcement** the plan
  describes for M11 are test-infrastructure scope beyond this pass; the existing fast e2e
  lane (`make e2e-fast`) was re-verified against this chart's deployment but wasn't
  expanded.
