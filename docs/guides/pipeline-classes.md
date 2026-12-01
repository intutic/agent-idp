# Pipeline classes

A `PipelineClass` names the engine a `ModelBuild` runs on, the way a `ServingClass` names how a
pool is served. A build names one in `spec.pipelineClassName`; a build that names none runs on the
platform's Argo Workflows, as before. Two providers: `argo-workflows` (the platform's Argo, the
same as naming no class), `kubeflow-pipelines`, which runs builds as runs of a standalone
[Kubeflow Pipelines](https://github.com/kubeflow/pipelines) over its REST API, and `kueue-job`,
which runs each build as one Job that Kueue admits, here or on another cluster of the fleet
([below](#builds-across-the-fleet-kueue-job-and-multikueue)).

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
- **arm64.** ML Metadata's image is amd64-only at 2.18.2 (one manifest); on arm64 nodes it runs
  under emulation.

`PlatformInventory` lists `kubeflow-pipelines` (the `ml-pipeline` API server in `kubeflow`).
Kubeflow Pipelines' multi-user mode is not a provider ([deferred](../roadmap/deferred.md)).

## Data Science Pipelines on Open Data Hub or OpenShift AI

A `kubeflow-pipelines` class can name a `DataSciencePipelinesApplication` (DSPA) in place of an
endpoint. Data Science Pipelines is Kubeflow Pipelines as Open Data Hub ships it, one API server
per DSPA:

```yaml
spec:
  provider: kubeflow-pipelines
  kubeflowPipelines:
    dataSciencePipelinesApplication: dspa   # immutable; endpoint and this exclude each other
    namespace: data-science                 # the DSPA's namespace, where its runs' pods go
    parameters: {bucket: models, object_store_endpoint: "http://minio.agentidp-system.svc.cluster.local:9000", object_store_provider: Minio}
```

- **Access.** The operator calls the DSPA's kube-rbac-proxy,
  `https://ds-pipeline-<name>.<namespace>.svc:8443`. It sends its ServiceAccount's token, read
  for every call, and trusts the cluster's service CA. Its ClusterRole has the verbs the proxy
  checks on `datasciencepipelinesapplications/api` (the chart's RBAC). Upload pipelines the same
  way: a token whose Role allows that subresource in the DSPA's namespace.
- **One Argo.** Set the DataScienceCluster's `aipipelines.argoWorkflowsControllers` to
  `Removed`, and leave the chart's `argo.instanceID` empty: the platform's Argo then runs the
  DSPA's Workflows too. Open Data Hub's own Argo takes over the cluster's Argo CRDs and the
  ClusterRoles named `argo-cluster-role` and `argo-aggregate-to-*`. Beside another Argo it stops
  at `ArgoResourcesNotOwned`, so two cannot share a cluster.
- **The DSPA's namespace** needs, as `kubeflow` does here:
  - the model store's Secret, which the build's steps read;
  - an `artifact-repositories` ConfigMap. The controller's default repository is the platform's,
    whose Secret is only in the pipelines namespace, so without this every pod of a run fails to
    mount it.
- **The model store** admits the DSPA's namespace and the DSP operator's, which checks the
  DSPA's object store: `objectStore.extraClientNamespaces: [<dspa namespace>, opendatahub]`
  (`redhat-ods-applications` on OpenShift AI).
- **Kueue.** The operator makes its fallback `default` LocalQueue in the DSPA's namespace, as in
  `kubeflow`. Kueue sends any pod there that names no queue through it, the DSPA's own pods
  included.

`hack/lanes/okd-sno.sh dsp` sets all of this up on single-node OKD with Open Data Hub 3.6, or, with
`OKD_SNO_DISTRO=ocp`, on single-node OpenShift with OpenShift AI. M62 passed on both (2026-11-30).

## Builds across the fleet: kueue-job and MultiKueue

A `kueue-job` class runs a build as one `batch/v1` Job: one container per pipeline, named in the
class. The Job is made suspended, in its tenant's Kueue queue, and Kueue starts it once admitted.
With `multiKueue: true`, the class sends its builds to the fleet through Kueue's
[MultiKueue](https://kueue.sigs.k8s.io/docs/concepts/multikueue/):

1. The build's Job is queued on the hub in its tenant's MultiKueue queue, `tenant-<name>-mk`. That
   queue has the tenant's quota plus the admission check `kueue.multiKueue.admissionCheck`.
2. Kueue admits it on the hub, then offers it to every worker cluster. The first worker whose own
   quota admits it runs it. The hub's Job runs no pods.
3. The worker's Job status comes back to the hub's Job, and the build reads it as it reads any run.
   Its container publishes its exports to the hub's object store, where they register as on any
   engine.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineClass
metadata: {name: fleet}
spec:
  provider: kueue-job                 # immutable
  kueueJob:
    namespace: agentidp-pipelines     # where the Jobs run, here and on the workers (default)
    multiKueue: true                  # immutable
    pipelines:
    - name: finetune-stub             # a ModelBuild's pipelineRef
      image: docker.io/rclone/rclone:1.75.2
      command: ["/bin/sh", "-c", "..."]
      env:                            # Secrets must exist where the Job runs: on the workers too
      - name: RCLONE_CONFIG_STORE_ACCESS_KEY_ID
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: accessKeyId}}
      resources: {requests: {cpu: "2", memory: 8Gi}}
    - name: aidp-rl-openrl            # an openrl build's pipelineRef
      image: ghcr.io/intutic/model-onboard:<tag>
      command: [python3, /app/export_adapter.py]
      env: [...]                      # S3_BUCKET, AWS_ENDPOINT_URL and the store's credentials
      rlServer:
        image: ghcr.io/intutic/openrl-server:<tag>
        resources: {requests: {cpu: "1", memory: 4Gi}}
        loopResources: {requests: {cpu: 500m, memory: 1Gi}}
```

A build's parameters reach the container as `PARAM_<NAME>` environment variables:

- `PARAM_METHOD`;
- `PARAM_EXPORT_PREFIX` and `PARAM_EXPORT_COUNT`;
- `PARAM_BASE_MODEL`;
- `PARAM_DATASET_TYPE`.

Export `i` goes to `<export-prefix>/export-<i>`, as on Kubeflow.

What it runs, and what it refuses with `UnsupportedPipeline`:

- **One container per build**, such as the stub and Unsloth.
- **An `openrl` build** (`spec.rl`) on a pipeline with `rlServer`. The Job's one pod runs what
  Argo's `aidp-rl-openrl` runs in two steps:
  - the OpenRL server, a native sidecar bound to 127.0.0.1;
  - the build's loop against it, as an init container;
  - then the pipeline's own container, which publishes the adapter the loop saved from `/data`
    (read-only). `images/model-onboard/export_adapter.py` does it, as on Argo, given
    `S3_BUCKET` and the store's credentials in the pipeline's `env`.

  The three share an emptyDir (`rlServer.dataSize`, 20Gi by default), and the pod gets no
  service-account token. The loop sees the server's data read-only, and none of the build's
  parameters or Secrets. An `openrl` build on a pipeline without `rlServer` is refused, as is any
  other build on a pipeline with one.
- **A tenant to queue for.** A `multiKueue` build whose namespace names no tenant (no Workspace) has
  no MultiKueue queue.
- **Only the class's pipelines:** a `pipelineRef` the class does not list is refused.

Ready: Kueue is on and served here. A `multiKueue` class also needs the operator's MultiKueue
admission check to exist and be `Active`, meaning its workers are connected.

### What the operator makes, and what you make

On a MultiKueue manager (`kueue.multiKueue.admissionCheck` set), each Tenant gets:

- its MultiKueue ClusterQueue, and its LocalQueue in each `multiKueue` class's namespace;
- on each worker the MultiKueueConfig names, the same namespace and LocalQueue. Kueue runs a
  dispatched build there. The LocalQueue points at the worker's `kueue.multiKueue.workerQueue`
  (`agentidp-builds`), whose quota is the worker's own. A worker that leaves the config loses its
  queues. They get there by the hub's fleet backend:
  - an OCM ManagedCluster: through a ManifestWork;
  - a Karmada member (the hub's `fleet.karmada.kubeconfigSecret`): as templates on the Karmada
    control plane, the namespace and the tenant's LocalQueue, with a PropagationPolicy naming
    exactly the Karmada workers. With none left, or the tenant deleted, the operator deletes the
    templates: Karmada keeps what a deleted policy alone propagated. The operator's role there
    (`config/karmada/operator-rbac.yaml`) allows LocalQueues.

What the operator does not make (`hack/fleet/setup-multikueue.sh` does it on the fleet lane):

- Kueue on each worker, and its build ClusterQueue.
- On OCM, the right for its work agent on each worker to manage Kueue LocalQueues: a ClusterRole
  labelled `open-cluster-management.io/aggregate-to-work: "true"`.
- On Karmada, Kueue's LocalQueue CRD on karmada-apiserver, without its conversion webhook (which
  lives on the hub), so the operator can store the templates there.
- The ServiceAccount the manager acts as there, with Kueue's MultiKueue worker role, and its
  kubeconfig in a Secret on the hub.
- The MultiKueueClusters, MultiKueueConfig and AdmissionCheck.
- The object store's Secret on each worker. On the lane it also carries the store's address for
  the workers, key `endpoint`.
- A way for the workers to reach the hub's store. On the lane that is MinIO on a NodePort with
  `externalTrafficPolicy: Local`, admitted by `objectStore.extraClientCIDRs`. With the default
  policy, kube-proxy rewrites the client's address to one in the pod range, which the CIDR never
  matches.
- The manager's Kueue integrations. MultiKueue watches every integrated job kind on every worker,
  and a worker that lacks one of those CRDs never connects (`ClientConnectionFailed`). Kueue's
  default list includes MPIJob, Ray, JobSet, AppWrapper, TrainJob and LeaderWorkerSet. Either
  install those CRDs on the workers, or narrow the manager's `integrations.frameworks`. The lane
  script narrows them to `batch/job` and `pod`, which is all the platform queues.

```bash
make fleet-up-multikueue          # the OCM lane, then hack/fleet/setup-multikueue.sh
make fleet-up-multikueue-karmada  # the Karmada lane, then FLEET_BACKEND=karmada hack/fleet/setup-multikueue.sh
```

The script also loads an openrl build's images (`MULTIKUEUE_IMAGES`) into each worker.

Limits:

- Argo builds cannot go through MultiKueue: Kueue does not dispatch Argo Workflows. That is a
  trigger row in [deferred.md](../roadmap/deferred.md).
- OCM's kueue-addon is not used: its release speaks Kueue's v1beta1 API, which Kueue v0.20 no
  longer serves.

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
- kueue-job:
  - unit (`pkg/pipelinerunner/job`): the suspended Job, its queue and parameters, finding, status
    and cancelling;
  - envtest (`internal/controller/pipelineclass_kueuejob_test.go`): Ready from Kueue and the
    MultiKueue check, the immutability rules, each tenant's MultiKueue queues and its ManifestWorks
    to the workers, a build's Job in its tenant's queue, and the refusals.
- M23j (`test/e2e/m23j_multikueue_test.go`, on `make fleet-up-multikueue` via `make e2e-fleet`):
  - a build admitted on the hub runs on a spoke, and the hub's Job runs no pods;
  - its export registers on the hub;
  - with one spoke's quota at zero, the next build runs on the other.
