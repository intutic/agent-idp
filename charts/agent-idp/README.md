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

## Kyverno baseline (`kyverno.enabled`)

Requires Kyverno itself installed separately (a genuine third-party upstream, like
cert-manager — see `hack/kind/bootstrap.sh`). `templates/kyverno/policies.yaml` ships four
`ClusterPolicy` objects, `validationFailureAction` controlled by
`kyverno.validationFailureAction` (default `Audit`, flip to `Enforce` once a cluster's
workloads are confirmed compliant):

- **`agentidp-generate-default-deny-networkpolicy`** — generates a default-deny
  `NetworkPolicy` into any namespace a `Workspace` CR appears in.
- **`agentidp-require-runtimeclass-sandbox-pods`** — requires `spec.runtimeClassName` on
  any pod carrying agent-sandbox's own `agents.x-k8s.io/created-by` label (verified live
  against a real kind cluster — agent-sandbox pods carry only its own label domain, never
  ours; see the policy file's doc for why).
- **`agentidp-disallow-privileged-workspace`** / **`agentidp-require-no-automount-workspace`**
  — forbid privileged containers/hostNetwork/hostPath, and require
  `automountServiceAccountToken: false`, on pods in a namespace that has a `Workspace` CR.
  Scoped via a live Kyverno `apiCall` context (checking for a `Workspace` in the pod's
  namespace at validation time), not a generated namespace label — see the policy file's
  design note for why an earlier label-generation approach was reverted (generating onto a
  pre-existing cluster-scoped `Namespace` silently no-ops without `synchronize: true`, which
  in turn needs Kyverno holding cluster-wide `delete` on `v1/Namespace`, a blast-radius
  tradeoff judged worse than a read-only `apiCall`).

**Not covered**: Pod Security Standards labels (`pod-security.kubernetes.io/enforce`) are
NOT auto-applied to Workspace namespaces by this chart, for the same reason above — treat
PSS labeling as a namespace-provisioning-time responsibility for whatever creates tenant
namespaces, not something Kyverno injects here.

## NetworkPolicy baseline (`networkPolicy.enabled`)

`templates/networkpolicy/*.yaml`: default-deny for this chart's own namespace (excluding
the operator pod, which needs broad access — see `baseline.yaml`'s doc for a real bug this
exclusion had to get right: an empty-podSelector DNS-egress rule that unintentionally swept
the operator into "egress restricted to just DNS" and broke its API server access entirely),
same-namespace traffic allowed between this chart's own control-plane services, plus narrow
cross-namespace/external pinholes (LiteLLM ingress from any tenant namespace + egress to the
public internet; MinIO ingress from Argo/the pipelines namespace; mockllm ingress from
kagent). Pure v1 `NetworkPolicy` — enforced by any CNI that implements it, no
CiliumNetworkPolicy-specific (FQDN/L7) rules, since the one thing that would need those
(egress-gateway's SNI/FQDN allowlist) already enforces it in the guardian binary itself.

## Known scope boundaries (M11)

Documented here rather than silently glossed over:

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
- **PSS enforcement labels** on Workspace namespaces are a provisioning-time responsibility,
  not auto-applied — see the Kyverno section above.
- **The 2-CNI-lane e2e matrix and full chaos/soak testing** the plan describes for M11 are
  large test-infrastructure scope; see `test/e2e/m11_hardening_test.go` for what did land
  (a NetworkPolicy enforcement probe and a chaos drill) versus what didn't (multi-CNI runs,
  a multi-hour soak).
