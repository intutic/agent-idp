# agent-idp

Helm chart for Agent-IDP — a Kubernetes-native platform for deploying, sandboxing, and
governing AI agents.

## Scope

This chart consolidates every component this project deploys **itself**:

- the operator (controller-manager), its RBAC, and admission webhooks
- every CRD (`crds/`)
- LiteLLM + its dedicated Postgres (provider routing)
- the metering pipeline: usage-postgres, `cmd/usage-ingest`, an OTel Collector
- MinIO (a development object store, off by default: `minio.enabled`) + its bucket bootstrap; see "Object store"
- both Argo `ClusterWorkflowTemplate`s (model onboarding, fine-tune export-publish) and the
  `agentidp-pipelines` namespace + executor RBAC they run in
- the shared sandbox warm pool (`pool-standard`) and an optional dummy `gvisor`
  `RuntimeClass` for clusters without real gVisor
- the `mockllm`/`harness-echo` test doubles (gated off by default — see `devMode` below)
- the built-in classes: `HarnessClass`, `SandboxClass`, `ServingClass`, `PipelineClass`
- the agentgateway `Gateway` agents are called through (`agentgateway.enabled`) and Dex for sign-in (`dex.enabled`), both off by default
- a default `GuardrailPolicy` named `default-guardrails`, matching the name the
  `ManagedAgent` admission webhook defaults `spec.guardrails.policyRef` to when unset

It does **not** install the genuine third-party upstreams the operator depends on: Cilium,
cert-manager, kagent, agent-sandbox, the KubeRay operator, Argo Workflows itself, Kyverno,
Volcano, or Kueue. Those remain documented prerequisites — see `hack/kind/bootstrap.sh` for
the exact commands and version pins (`hack/versions.env`) this project develops and tests
against.

## Install

The chart's defaults need three upstreams in the cluster (`hack/kind/bootstrap.sh` has the commands and versions):

- cert-manager
- Argo Workflows, or `--set workflowTemplates.enabled=false`
- agent-sandbox with its extensions, or `--set sandboxPool.enabled=false`

Declarative agents also need kagent, and pools with `spec.serving.mode: RayService` the KubeRay operator. On a
cluster without Cilium, set `networkPolicy.apiServerEgress` to mode `cidr` (see `values.yaml`).

```bash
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
`+kubebuilder:rbac`/CRD markers in `api/v1beta1/*.go`) — run it after any API type change,
before committing.

## Kyverno baseline (`kyverno.enabled`)

Requires Kyverno itself installed separately (a genuine third-party upstream, like
cert-manager — see `hack/kind/bootstrap.sh`). `templates/kyverno/policies.yaml` ships four policies
in Kyverno's CEL kinds (`policies.kyverno.io/v1`, Kyverno 1.19 or later): one `GeneratingPolicy`
and three `ValidatingPolicy` objects, whose `validationActions` follow
`kyverno.validationFailureAction` (default `Audit`; `Enforce` becomes `Deny`, so flip it once a
cluster's workloads are confirmed compliant). Each reports to its namespace's PolicyReport.

- **`agentidp-generate-default-deny-networkpolicy`** — generates a default-deny
  `NetworkPolicy` into any namespace a `Workspace` CR appears in.
- **`agentidp-require-runtimeclass-sandbox-pods`** — requires `spec.runtimeClassName` on
  any pod carrying agent-sandbox's own `agents.x-k8s.io/created-by` label (verified live
  against a real kind cluster — agent-sandbox pods carry only its own label domain, never
  ours; see the policy file's doc for why).
- **`agentidp-disallow-privileged-workspace`** / **`agentidp-require-no-automount-workspace`**
  — forbid privileged containers/hostNetwork/hostPath, and require
  `automountServiceAccountToken: false`, on pods in a namespace that has a `Workspace` CR.
  Scoped by a live `resource.list` of `Workspace`s in the pod's namespace at validation time,
  not a generated namespace label — see the policy file's
  design note for why an earlier label-generation approach was reverted (generating onto a
  pre-existing cluster-scoped `Namespace` silently no-ops without `synchronize: true`, which
  in turn needs Kyverno holding cluster-wide `delete` on `v1/Namespace`, a blast-radius
  tradeoff judged worse than a read-only `apiCall`).

**Not covered**: Pod Security Standards labels (`pod-security.kubernetes.io/enforce`) are
NOT auto-applied to Workspace namespaces by this chart, for the same reason above — treat
PSS labeling as a namespace-provisioning-time responsibility for whatever creates tenant
namespaces, not something Kyverno injects here.

## Kueue + Volcano scheduling (`kueue.enabled` / `volcano.enabled`) — M12e

Two separate schedulers, deliberately never stacked on the same workload:

- **Volcano owns serving** (`volcano.enabled`): gang scheduling for `ModelPool` →
  `RayService` worker groups, so a multi-worker RayCluster either places all its pods
  together or none of them — no partial-gang deadlock waiting on GPUs the rest of the
  group can't get either. Requires the KubeRay operator itself installed with
  `--set batchScheduler.name=volcano` (a `hack/kind/bootstrap.sh` concern, not this
  chart's) — that's what actually turns gang scheduling on for every RayCluster KubeRay
  creates; `volcano.enabled` here only creates a default `Queue`
  (`templates/volcano/serving-queue.yaml`) and threads its name into the operator as
  `VOLCANO_QUEUE`, which `pkg/ray/rayservice_builder.go` sets as a `volcano.sh/queue-name`
  label on generated RayService objects.
- **Kueue owns training quota** (`kueue.enabled`): per-tenant GPU/CPU quota over Argo
  fine-tune `Workflow` pods, via Kueue's plain-Pod integration
  (`kueue.x-k8s.io/queue-name` label set on `spec.podMetadata` by
  `pkg/pipelinerunner/argo`'s builder) — this closes a real, previously-unenforced gap:
  `Tenant.spec.quotas.maxGPUs` existed in the CRD since M7 but nothing ever read it.
  `TenantReconciler` creates a per-tenant `ClusterQueue`/`LocalQueue` pair (independent of
  this chart-level gate, controlled by `operator.env.kueueEnabled`) with
  `nvidia.com/gpu` `nominalQuota` from that field; `kueue.enabled` here additionally
  creates a tenant-less fallback queue (`templates/kueue/default-queues.yaml`) any
  ModelBuild not resolvable to a Tenant falls back to.

**KAI Scheduler in place of Volcano** (`kai.enabled`, M66): serving pods go to KAI instead,
Standalone pools' pods as well as Ray pools', each tenant's in its own KAI Queue with its GPUs held
to `maxGPUs`. KubeRay runs one batch scheduler per install, so `kai.enabled` and `volcano.enabled`
are exclusive (the chart refuses both). See
[docs/guides/serving-schedulers.md](../../docs/guides/serving-schedulers.md).

**Why Kueue never touches the serving path**: Kueue's own `RayService` support (since
v0.17) force-flips `spec.suspend=false` on admission and requires disabling Ray's in-tree
autoscaling unless the `ElasticJobsViaWorkloadSlices` feature gate is on — both conflict
with this chart's scale-to-zero default (`enableInTreeAutoscaling:
pool.Spec.ScaleToZero`). Running Kueue and Volcano on the *same* workload is also
undocumented/unsupported upstream (both manipulate suspend/gating independently). Volcano
alone covers what serving actually needs (gang placement); Kueue alone covers what
training actually needs (quota admission) — no workload carries both.

**Not covered in v1**: Kueue's plain-Pod integration makes every pod its own `Workload` —
there's no workflow-level gang admission for a multi-step fine-tune pipeline (early steps
can start while later ones wait on quota). Acceptable for the current single-container-step
`ClusterWorkflowTemplate`s; would need Kueue's `pod-group-name`/`pod-group-total-count`
labels if a future pipeline needs true all-steps-together admission.

**Verified live** (real GKE cluster, Kueue v0.19.1, Volcano v1.15.1, KubeRay v1.6.2, Aug
2026) — both risks flagged as unverified/undocumented when this feature was built turned
out to hold: `volcano.sh/queue-name` does propagate RayService → RayCluster (KubeRay's own
docs only confirm this for RayCluster/RayJob), and both head and worker pods carry
`schedulerName: volcano`, with a real `scheduling.volcano.sh` `PodGroup` created for the
RayCluster. On the Kueue side, a ModelBuild's Workflow correctly resolved to its tenant's
own queue and a real `kueue.x-k8s.io` `Workload` was admitted against it. One correction
found live: `ModelArtifact`'s onboarding runs (submitted with no queue label, on purpose —
see `internal/controller/modelartifact_controller.go`) are **not** actually unmanaged by
Kueue as originally assumed — Kueue's `LocalQueueDefaulting` auto-admits any unlabeled pod
in a managed namespace against a LocalQueue literally named `default`, and this chart
always creates one, so onboarding runs still consume the shared fallback queue's quota,
just without per-tenant attribution.

**GKE-specific operational gotcha**: the official `volcano-sh/volcano` Helm chart (as of
v1.15.1) hardcodes `priorityClassName: system-cluster-critical` on its controller/
scheduler/admission Deployments and its `volcano-admission-init` Job. GKE restricts that
priority class (and `system-node-critical`) to Google-managed namespaces only — a plain
`helm install` of this chart fails on real GKE with `insufficient quota to match these
scopes: [{PriorityClass In [system-node-critical system-cluster-critical]}]`, even though
it installs fine on kind (no such restriction there). Worked around by rendering the chart
(`helm template`) and stripping the four `priorityClassName: system-cluster-critical`
lines before applying — not something this chart or `hack/kind/bootstrap.sh` automates
(kind doesn't need the workaround), but a real GKE install must apply it manually until
upstream exposes a values override.

## Efficiency reports and scale to zero

Both are off by default, and are set under `operator.env`:

- **`efficiency.enabled`** makes the operator judge what is idle or the wrong size, and write an `EfficiencyReport`
  for each. `costProvider` and `costAddress` add prices from OpenCost or Kubecost, which the chart does not install.
  With `efficiency.apply` as well, it stops what is idle on objects whose owner annotated them
  ([docs/guides/efficiency.md](../../docs/guides/efficiency.md)).
- **`kedaHTTPNamespace`**, the namespace of KEDA's HTTP add-on, lets a Standalone `ModelPool` stop when idle and start
  on the next request. It applies to every pool with `minReplicas: 0` and `scaleToZero: true`, which are the defaults
  ([docs/guides/modelpool-autoscaling.md](../../docs/guides/modelpool-autoscaling.md#standalone-scaling-to-zero)).

## User roles (`userRoles.enabled`)

The chart ships a viewer, editor and admin ClusterRole for every CRD (`<kind>-viewer-role`,
`<kind>-editor-role`, `<kind>-admin-role`) and three aggregates that collect them by label:
`agentidp-viewer` (get/list/watch everything under `platform.agentidp.io`), `agentidp-editor`
(create/update/delete too) and `agentidp-admin` (`*`). Bind an aggregate, not a per-kind role:

```bash
kubectl create rolebinding team-a-editors --clusterrole=agentidp-editor --group=team-a -n team-a
```

The operator does not use these roles. They mirror `config/rbac` (the kustomize install);
`make check-user-roles` fails when a CRD lacks a trio or the two copies drift. The Kubernetes
API stays the write API — `ApprovalRequest` decisions still need the approver Role
`approvals.enabled` renders (see M18).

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

## Object store (`objectStore`)

Model onboarding (ModelArtifact), fine-tuning (ModelBuild) and ModelPools that serve an `s3://`
artifact need an S3-compatible object store. Bring your own: AWS S3, Google Cloud Storage
through its S3 interoperability, Ceph RGW, SeaweedFS, or anything else that speaks the S3 API.

1. Create the bucket (`objectStore.bucket`, default `models`).
2. Create a Secret with keys `accessKeyId` and `secretAccessKey`, in the release namespace and in
   `workflowTemplates.pipelinesNamespace` (the onboarding and fine-tune workflows run there):

   ```bash
   for ns in agentidp-system agentidp-pipelines; do
     kubectl -n "$ns" create secret generic my-object-store \
       --from-literal=accessKeyId=... --from-literal=secretAccessKey=...
   done
   ```
3. Install with `--set objectStore.credentialsSecret=my-object-store`, plus
   `objectStore.endpoint` (for example `https://storage.googleapis.com`) for anything but AWS S3,
   and `objectStore.region`. Set `objectStore.provider` to the store's kind as rclone names it
   (`Ceph`, `Cloudflare`, `Wasabi`, ...) when it is not AWS S3 or GCS, which are recognised from
   the endpoint: S3-compatible stores differ in how they sign requests, and a mismatch shows as
   `SignatureDoesNotMatch`. Verified against AWS-compatible MinIO and GCS (2026-10-23).

The operator copies the Secret into each ModelPool's namespace. Model sync and the pipeline steps
use rclone (MIT), `objectStore.clientImage`.

MinIO is AGPL-3.0, so the chart does not install it by default. `minio.enabled: true` installs a
single-node MinIO as a development store, with its credentials written as `agentidp-object-store`
in both namespaces; `dev-values.yaml` does this for kind and CI. Don't use it in production.

## Known scope boundaries (M11)

Documented here rather than silently glossed over:

- **The Argo `artifactRepository` integration** (pointing Argo's own
  `workflow-controller-configmap`, in Argo's own namespace, at the object store) is
  deliberately left out of the chart itself — see `values.yaml`'s `minio` comment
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
