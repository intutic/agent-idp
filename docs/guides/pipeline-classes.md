# Pipeline classes

A `PipelineClass` names the engine a `ModelBuild` runs on, the way a `ServingClass` names how a
pool is served. A build names one in `spec.pipelineClassName`; a build that names none runs on the
platform's Argo Workflows, as before. Two providers: `argo-workflows` (the platform's Argo, the
same as naming no class) and `kubeflow-pipelines`, which runs builds as runs of a standalone
[Kubeflow Pipelines](https://github.com/kubeflow/pipelines) over its REST API.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineClass
metadata: {name: kubeflow}
spec:
  provider: kubeflow-pipelines          # immutable
  kubeflowPipelines:
    endpoint: http://ml-pipeline.kubeflow.svc.cluster.local:8888
    namespace: kubeflow                 # where Kubeflow runs pods (default)
    parameters:                         # every build's run gets these, where its pipeline declares them
      bucket: models
      object_store_endpoint: http://minio.agentidp-system.svc.cluster.local:9000
      object_store_provider: Minio
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: coder-lora, namespace: team-a}
spec:
  method: unsloth-qlora
  base: {artifactRef: qwen-base}
  exports: [{format: lora, target: vllm-dynamic-lora}]
  pipelineRef: agentidp-finetune-unsloth   # a Kubeflow pipeline; its newest version runs
  pipelineClassName: kubeflow              # immutable
```

The chart installs classes from `pipelineClasses` in its values (none by default). A class is
Ready when its engine answers: Argo's Workflow API is served, or Kubeflow's API server passes its
health check (rechecked every minute). `kubectl get pipelineclasses` shows it. A build on a class
that is missing or not Ready waits, and its `TrainingComplete` condition says
`PipelineClassNotFound` or `PipelineClassNotReady`.

## What a build on a kubeflow-pipelines class does

- **Submit.** The operator reads the newest version of the pipeline `pipelineRef` names, and
  creates a run from that spec, inline, with the build's parameters. The run's display name is
  `agentidp/modelbuild/<namespace>/<build>/<uid>`: Kubeflow runs have no labels, and the operator
  finds a build's run by that name, so a build deleted and created again under the same name never
  adopts its predecessor's run.
- **Parameters.** A build's parameters (see the contract below) are sent with underscores for
  hyphens, the class's `parameters` beside them (the build's win), and only those the pipeline
  declares, converted to the type it declares.
- **Quota.** The tenant's Kueue queue label is added to every executor of the run, through the
  spec's Kubernetes platform config, so the steps that do the work are admitted against the
  tenant's quota. Each tenant's LocalQueue is made in the class's `namespace` as well as the
  pipelines namespace (when that namespace exists), and so is the fallback queue
  (`kueue.defaultQueue`) that builds with no tenant are labelled with. Kubeflow's driver pods take only the
  install-wide `DRIVER_POD_LABELS`; they request no GPU and run unqueued.
- **Status.** `SUCCEEDED` is success; `FAILED`, `CANCELED` and `SKIPPED` fail the build; an empty
  or unknown state waits. `status.workflowRef` is the run id.
- **Exports.** As on Argo, export *i* is read from `s3://<bucket>/<export_prefix>/export-<i>/`
  once the run succeeds, and each becomes a `ModelArtifact` that verifies from the store.
- **Deletion** terminates the run. While the class is Ready the build keeps its finalizer until
  Kubeflow confirms (an engine that refuses is retried); a class that is not Ready has no engine
  to reach, and the build goes without it. A class itself stays while any build names it.
- **Immutable:** a build's `pipelineClassName`, and a class's provider, endpoint and namespace (a
  build finds its run at the endpoint; moving it would submit the build again elsewhere).

### The pipeline contract

A pipeline that runs builds declares any of these inputs and writes export *i* under
`<export_prefix>/export-<i>/` in the bucket:

| Input | Value |
|---|---|
| `method`, `base_artifact_ref`, `dataset_type`, `dataset_ref` | the build's spec |
| `base_model` | the base ModelArtifact's source ref (a Hugging Face repo id) |
| `export_prefix`, `s3_prefix` | `builds/<namespace>/<build>` |
| `export_count` | the number of exports |
| `adapter_name` | `export-0` |
| `rl_image`, `rl_command` | an `openrl` build's loop |

`hack/kfp/finetune_pipeline.py` has two, compiled into the YAML beside it by `hack/kfp/compile.sh`
(the Kubeflow SDK at `KFP_VERSION`, in a container):

- `agentidp-finetune-stub` publishes one small descriptor per export without training, the lane
  M62 runs;
- `agentidp-finetune-unsloth` is the Kubeflow twin of the chart's `aidp-finetune-unsloth-real`: an
  Unsloth QLoRA fine-tune on one GPU, its adapter export 0. Build `images/unsloth-finetune`
  yourself and compile with `UNSLOTH_IMAGE=<your ref>`.

Both read the model store's credentials from its Secret (`agentidp-object-store`) in Kubeflow's
namespace. Upload one through Kubeflow's UI or API (`POST /apis/v2beta1/pipelines/upload`).

## Installing Kubeflow Pipelines beside the platform

`hack/kind/install-kfp.sh` (bootstrap runs it with `WITH_KFP=1`, after the chart) installs
standalone Kubeflow Pipelines at `KFP_VERSION` from its `cluster-scoped-resources` and
`env/platform-agnostic` manifests. What it changes:

- **Argo.** Kubeflow bundles its own Argo controller, namespaced to `kubeflow`, and minimal
  `argoproj.io` CRDs. The CRDs are dropped (the platform's full ones stay; `ARGO_WORKFLOWS_VERSION`
  is the version Kubeflow tests). The platform's cluster-wide controller would also run Kubeflow's
  Workflows, so it runs with an instance ID: the chart's `argo.instanceID`, which the operator
  stamps on every Workflow it creates, and the same value in `workflow-controller-configmap`
  (bootstrap sets `agentidp` on both). Once a controller has an instance ID, a Workflow without
  the label never runs: let runs in flight finish before turning it on.
- **No authentication.** Standalone Kubeflow Pipelines, its MySQL and ML Metadata authenticate
  no one. A NetworkPolicy admits to them only Kubeflow's own pods and the operator.
- **The model store.** Its Secret is copied into `kubeflow`, and the chart's MinIO admits that
  namespace (`objectStore.extraClientNamespaces: [kubeflow]`, set in `dev-values.yaml`).
- **Kueue.** The `kubeflow` namespace is labelled to be managed (upstream Kueue manages it
  anyway; Red Hat's needs the label).
- **Only what a run needs.** The UI, its visualization server, viewer controller and gRPC-web
  proxy, and the v1 metadata writer are left out: builds go through the API, and on a busy kind
  node the visualization server's Jupyter kernel and the emulated writer cost real CPU.
- **arm64.** ML Metadata's image is amd64-only at 2.18.0 (one manifest); on arm64 nodes it runs
  under emulation.

`PlatformInventory` lists `kubeflow-pipelines` (the `ml-pipeline` API server in `kubeflow`).
Kubeflow Pipelines' multi-user mode and Open Data Hub's Data Science Pipelines are not providers
([deferred](../roadmap/deferred.md)); beside Data Science Pipelines, set `argo.instanceID`
([OpenShift](openshift.md)).

## How this is tested

- Unit (`pkg/pipelinerunner/kfp`, against an `httptest` server): the inline spec with the queue
  label on every executor, typed and filtered parameters, finding a run by owner, the state
  mapping, termination.
- envtest (`internal/controller/pipelineclass_controller_test.go`): Ready from the engine, the CEL
  rules, a build waiting for its class and then running on the class's runner, cancellation there,
  tenant LocalQueues in Kubeflow's namespace.
- M62 (`test/e2e/m62_pipeline_class_test.go`, in e2e-fast where Kubeflow is installed): the stub
  pipeline as a build on the class, its exports verified from the store, the executor admitted on
  the tenant's queue, an Argo build at the same time on the platform's controller and each
  controller running only its own Workflow, and deletion terminating a run.
