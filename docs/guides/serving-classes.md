# Serving classes

A `ServingClass` names how a `ModelPool` is served beyond its engine, the way a `SandboxClass`
names where an agent's harness runs. A pool names one in `spec.serving.className`; a pool that names
none is served as before. Two providers:

- [AIBrix](https://github.com/vllm-project/aibrix): its controllers load LoRA adapters into vLLM at
  run time and scale a pool with their own autoscaler.
- [NVIDIA NIM](#nvidia-nim): the pool's model is a NIM image, which NVIDIA's NIM Operator runs on
  the pool's GPUs.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: aibrix-lora}
spec:
  provider: aibrix                 # immutable
  aibrix:
    adapters: true                 # spec.adapters become AIBrix ModelAdapters
    autoscaler: None               # None | HPA | KPA | APA; None keeps the pool's own HPA or KEDA
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: coder, namespace: team-a}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-base
  adapters: [{name: python, artifactRef: python-lora}]   # a ModelArtifact of format lora
  serving: {mode: Standalone, engine: vllm, className: aibrix-lora}
```

The chart installs classes from `servingClasses` in its values (none by default). A class is Ready
where the APIs it turns on are served: `ModelAdapter` for adapters, `PodAutoscaler` for an
autoscaler. `kubectl get servingclasses` shows it.

## What a pool on an aibrix class gets

**Adapters** (`aibrix.adapters: true`):

- The pool's pods carry AIBrix's labels (`model.aibrix.ai/name`, `adapter.model.aibrix.ai/enabled`;
  the Deployment's selector is untouched), vLLM runs with `--enable-lora` and
  `VLLM_ALLOW_RUNTIME_LORA_UPDATING`, and AIBrix's runtime sidecar (`aibrix-runtime`, the pin in
  `hack/versions.env`) runs beside it, sharing a volume. The operator adds the sidecar itself;
  AIBrix's Deployment webhooks are not installed.
- Each adapter becomes a `ModelAdapter` named `<pool>-<adapter>`, once its ModelArtifact is Verified
  and LicenseApproved (as the base model's must be). AIBrix's controller asks the sidecar to load
  it; the sidecar downloads it from the model store (its endpoint and keys come from the pool's
  copy of the store's Secret) and loads it into vLLM, which serves it under that name.
- `status.loadedAdapters` lists the adapters loaded on at least one replica. Each is a model of its
  own in the router, `pool-<namespace>-<pool>-lora-<adapter>`, routed to the Service AIBrix makes
  for the adapter, whose endpoints are only the replicas that loaded it: a new replica, which
  serves the base model before AIBrix loads its adapters, gets no adapter request.
- An adapter removed from `spec.adapters` is deleted (AIBrix unloads it) and its route goes.

**Autoscaling** (`aibrix.autoscaler` HPA, KPA or APA): an AIBrix `PodAutoscaler` on vLLM's running
requests per pod scales the pool between `autoscaling.minReplicas` and `maxReplicas`, in place of the
pool's HorizontalPodAutoscaler. A pool scaled by queue depth (`autoscaling.metric: QueueDepth`, KEDA)
cannot take one: two autoscalers on one Deployment fight, and admission refuses it. Editing the
class back to `None` deletes the PodAutoscaler.

The pool's NetworkPolicy admits AIBrix's controllers (namespace `aibrix-system`, the chart's
`operator.env.aibrixNamespace`) to the sidecar and to vLLM's metrics.

## KV cache offloading

`aibrix.kvCache` moves a pool's KV cache past GPU memory with AIBrix's offloading connector in
vLLM: blocks evicted from the GPU stay in host memory, and a prompt prefix seen before is loaded
from there rather than computed again. With `shared`, the pool's engines also keep the blocks as
files on one volume (AIBrix's SHFS backend), which outlives an engine and which every replica
reads.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: kv-offload}
spec:
  provider: aibrix
  aibrix:
    kvCache:
      engineImage: registry.example.com/vllm-aibrix-kvcache:v0.19.1-0.8.0   # images/vllm-aibrix-kvcache
      hostMemoryGiB: 8        # each replica's cache; its memory request and limit grow by it
      shared:                 # optional
        size: 100Gi
        storageClassName: standard-rwx
        accessMode: ReadWriteMany   # default; ReadWriteOnce for one node
        ingestion: Hot              # Hot (default), All or Evicted: which blocks go to the volume
```

- **The engine image** is `images/vllm-aibrix-kvcache`: vLLM `AIBRIX_KVCACHE_VLLM_VERSION`
  (v0.19.1) with AIBrix's `aibrix-kvcache` `AIBRIX_KVCACHE_VERSION` (0.8.0), compiled against
  that vLLM's torch. Build and push it yourself: the operator's own vLLM image has no connector. CI
  builds it (`.github/workflows/kvcache-image.yml`) whenever it or its pins change, and does not publish it.
  Three things decide the pins (found 2026-11-30):
  - The connector needs a vLLM that keeps the attention backends' `get_kv_cache_shape`, which
    v0.29 removed.
  - It patches vLLM's model runner when it loads. That patch works on v0.19, the line AIBrix
    verified. On v0.28 the patched hook never runs, and the first request fails with a
    `KeyError` on its id.
  - The PyPI wheel's CUDA ops are built against another torch and do not load into vLLM's, and
    the package has no fallback without them.
- **What the operator sets:** the connector (vLLM loads it through `kv_connector_module_path`),
  the host-memory cache, and `LD_LIBRARY_PATH` with the paths NVIDIA's images use, so the driver
  GKE mounts under `/usr/local/nvidia` is found. For `shared`, it also makes a claim
  `<pool>-kvcache`, owned by the pool, and mounts it at `/aibrix-kvcache`. It deletes that claim
  once the class drops `shared`.
- **Logs:** the connector logs through a logger vLLM does not configure, so the image ships a
  logging configuration (`VLLM_LOGGING_CONFIG_PATH`) that prints its lines beside vLLM's. That
  includes its `SEND`/`RECV` counters. `VLLM_LOGGING_LEVEL` no longer applies: edit the file.
- **Replicas on several nodes** need a `ReadWriteMany` class (Filestore, NFS, CephFS). With
  `ReadWriteOnce`, every replica must share a node. Several replicas on one shared GPU
  (`hardware.fractional: timeslice` or `mps`) each need `hardware.gpuFraction`, or the second
  engine refuses to start ([GPUs](gpu-hardware.md)).
- **GPU only:** the connector moves blocks with CUDA. Needs no AIBrix controller or API.
- **Checked on one L4** (GKE, Qwen2.5-0.5B, 2026-11-30), M61b, two cases:
  - A long prompt's blocks went to host memory.
  - With `shared` on a `ReadWriteOnce` `standard-rwo` claim, they were written to the volume
    with `ingestion: All`. A restarted engine, with an empty host-memory cache, then received
    them from the volume.

  M61c, on Filestore (`standard-rwx`, ReadWriteMany, NFS):
  - Two replicas shared one time-sliced L4, each at `gpuFraction: "0.45"`. The second received
    from the volume a prompt's blocks only the first had computed.
  - The GPU node's VM was then recreated. An engine on the new machine received the blocks the
    old one wrote.

  Two replicas on two GPU nodes at once is not checked: the project's GPU quota is one.

  An earlier check on AIBrix's own v0.5 image measured the benefit: a 2,890-token prefix evicted
  from the GPU came back from host memory in 0.08 s, against 0.98 s to compute it.
- **AIBrix's other shared backend**, an InfiniStore cluster, is not offered: it needs RDMA end to
  end ([deferred.md](../roadmap/deferred.md)).

## Agents on an adapter

An agent picks one of its pool's adapters:

```yaml
spec:
  model: {backend: VLLM, modelPoolRef: coder, loraAdapters: [{name: python}]}
```

Its key allows that adapter's route, and its harness asks for it. One adapter per agent: a key
allows one model. The adapter must be in the pool's `spec.adapters`; an agent's `uri` or
`artifactRef` must be unset or match the pool's. `objective` and `loraAdapters` do not combine (an
objective routes the base model). Until the adapter is loaded the agent's ModelReady says
`ModelPoolNotRegistered`. On a model that is not a pool's, `loraAdapters` is refused
(`LoraAdaptersUnsupported`).

## Rules

- `serving.className` needs `serving.mode: Standalone` and engine `vllm`, and is fixed for the
  pool's lifetime (CEL).
- Admission refuses: a class that does not exist (on create); adapters on a class that does not
  load them; adapters on a Standalone pool with no class (on create, or when the adapters or class
  change); QueueDepth autoscaling with an AIBrix autoscaler. A pool admitted before these rules,
  which named adapters with no class, keeps serving its base model, and its ServingClassReady
  condition says `AdaptersUnsupported`.
- A pool whose class is missing or not Ready waits, and ServingClassReady says why: serving without
  the class would drop what the class is for.

## Installing AIBrix

`hack/kind/install-aibrix.sh` (bootstrap runs it with `WITH_AIBRIX=1`) installs AIBrix's
ModelAdapter and PodAutoscaler controllers at `AIBRIX_VERSION`, from its standalone bundles. It
never installs AIBrix's dependency bundle, which would replace the cluster's Gateway API and Ray
CRDs, nor its gateway (the platform routes with its own; see
[the deferred row](../roadmap/deferred.md)). It changes three things: the adapter controller runs
with `--enable-runtime-sidecar` (AIBrix's direct path loads only `huggingface://` URLs), only the
ModelAdapter webhooks of its bundle are kept (the others mutate every Deployment and Pod in the
cluster), and requests are lowered for kind. `PlatformInventory` lists `aibrix`.

## NVIDIA NIM

A NIM is an image that serves one model on a GPU, with its own engine and an OpenAI API. A pool on a
`nim` class runs its artifact's NIM image as a `NIMService` of
[NVIDIA's NIM Operator](https://github.com/NVIDIA/k8s-nim-operator). NIM images are proprietary:
this project references them and never ships one.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: nim}
spec:
  provider: nim
  nim:
    authSecretName: ngc-api          # in each pool's namespace: NGC_API_KEY, the NIM's model download
    imagePullSecretName: ngc-pull    # in each pool's namespace: pulls the image from nvcr.io
    cacheSize: 50Gi                  # the volume each pool's NIM caches its model on
    env:                             # NIM's own settings, on every NIM of the class
    - {name: NIM_MAX_MODEL_LEN, value: "8192"}   # an 8B's full context needs more KV cache than an L4 holds
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: llama-8b, namespace: team-a}
spec:
  source: {type: oci, ref: "nvcr.io/nim/meta/llama-3.1-8b-instruct:1.15.5"}
  format: image                      # exactly an oci source
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: llama, namespace: team-a}
spec:
  baseModel: meta/llama-3.1-8b-instruct   # the name the NIM serves its model under
  artifactRef: llama-8b
  serving: {mode: Standalone, className: nim}
  hardware: {accelerator: gpu-l4, count: 1}
```

How it works:

- **The artifact onboards like any other.** Onboarding reads the image's manifest on its registry
  and records the manifest's digest. It records the image's `org.opencontainers.image.licenses`
  label as the licence where the image declares one. Nothing is copied.
- **The pool runs exactly that image.** The NIMService takes the tag pinned to the verified digest
  (`1.15.5@sha256:...`). It also gets the class's Secrets, `env` and cache volume, and the pool's GPUs
  with their node toleration and model affinity.
- **The cache volume** is ReadWriteOnce, sized by the class, unless the pool's `storage.cache` sets
  its size, StorageClass and access mode. Several replicas share it, so a pool that can run more
  than one needs `accessMode: ReadWriteMany`.
- **Context length.** A NIM serves its model's full context by default, and its engine refuses to
  start when that context's KV cache does not fit the GPU ("16.00 GiB KV cache is needed"). Cap it
  with `NIM_MAX_MODEL_LEN` in the class's `env`.
- **Placement and access.** On [KAI](serving-schedulers.md) the NIMService also gets KAI's scheduler
  and the tenant's queue. The pool's NetworkPolicy admits the router to it.
- **A share of a GPU.** `hardware.fractional: kai` puts the NIM on a KAI share, with KAI's
  `gpu-fraction` annotation and no whole GPU, where KAI caps a share's GPU memory (KAI's and the
  chart's `kai.gpuSharingMode: HamiCore`, [gpu-hardware.md](gpu-hardware.md#sharing-a-gpu)): the NIM
  then sees its share as the GPU and sizes its engine to it. Size the context to the share with
  `NIM_MAX_MODEL_LEN`. Where KAI caps nothing, the pool reports `UnsupportedOnNIM`.
- **Serving.** The pool serves once the NIM is Ready. Its endpoint is
  `http://<pool>.<namespace>.svc.cluster.local:8000/v1`, and it is registered in the router as any
  pool is.
  - `baseModel` must be the name the NIM serves, since the router sends it. A mismatch reports
    `BaseModelMismatch`, naming the right one.
  - A pool whose pods cannot be placed says why (`Unschedulable`).
- **Replicas.** `minReplicas` sets the count. When `maxReplicas` lies above it, the NIM Operator's
  HPA scales on CPU toward `targetCPUUtilizationPercentage`, as a Standalone pool's HPA does.

What a NIM does not do is refused, at admission and at reconcile (`UnsupportedOnNIM`):

- another `serving.mode` or `engine`;
- `adapters` or `quantization`;
- `disaggregation`;
- `routing.mode: InferencePool`;
- `autoscaling.metric: QueueDepth`;
- a pool without a GPU;
- more than one replica on a ReadWriteOnce cache;
- a KAI share where KAI caps no GPU memory (reconcile only);
- an artifact that is no NIM image.

A NIM image on a pool without a nim class is refused too.

### The NGC Secrets

The NGC API key must come from an account entitled to NIM images: NVIDIA's Developer Program
(free, for development and testing) or NVIDIA AI Enterprise. A key from any other NGC account is
valid but pulls no NIM: onboarding then fails with "no pull access ... not entitled".

The NGC API key is yours to keep: the operator never reads or handles it. Create these, typing the
key at the prompt so it stays out of your shell history and out of chat:

```bash
read -rs NGC_API_KEY
```

```bash
kubectl -n team-a create secret generic ngc-api --from-literal=NGC_API_KEY="$NGC_API_KEY"
```

```bash
kubectl -n team-a create secret docker-registry ngc-pull --docker-server=nvcr.io --docker-username='$oauthtoken' --docker-password="$NGC_API_KEY"
```

```bash
kubectl -n agentidp-pipelines create secret generic aidp-oci-registry --from-literal=username='$oauthtoken' --from-literal=password="$NGC_API_KEY"
```

```bash
unset NGC_API_KEY
```

Run all of them in the same shell: a tool that runs each command in a fresh shell (the Claude
desktop app's message box does) loses `NGC_API_KEY` between them and creates empty Secrets. Typed
into one terminal, they can also be joined into one line with `&&`.

The first two go in each namespace whose pools run NIMs. The third lets onboarding read the image's
manifest on nvcr.io (`workflowTemplates.ociCredentialsSecret`). Onboarding sends its credentials
only to nvcr.io, and only to an https token service there: an artifact on any other registry is
read anonymously, so a ModelArtifact naming someone else's registry never receives the key. For
another private registry, add the key `registry` (for example `--from-literal=registry=ghcr.io`).

### Installing the NIM Operator

`hack/serving/install-nim-operator.sh` installs it at `NIM_OPERATOR_VERSION` (`hack/versions.env`),
from NGC's Helm repository, into `nim-operator`. Nodes need `nvidia.com/gpu`: GKE's managed drivers,
or NVIDIA's GPU Operator. The GKE serving lane runs it with `WITH_NIM=1`. A `nim` class is Ready
where the NIMService API is served, and `PlatformInventory` lists `nim-operator`.

## How this is tested

- envtest (`internal/controller/servingclass_controller_test.go`, the ModelPool webhook tests) with
  AIBrix's CRDs vendored: Ready, the Deployment's wiring, ModelAdapters, router registration and
  removal, the PodAutoscaler in place of the HPA, the CEL and admission rules.
- M61 (`test/e2e/m61_serving_class_test.go`, nightly): real vLLM on CPU with Qwen2.5-0.5B and a
  public LoRA onboarded into the model store; the adapter loads and answers through the router, an
  agent naming it answers through the gateway, a PodAutoscaler takes the replica count, and removing
  the adapter unloads it and its route.
- NIM:
  - unit (`pkg/nim`): the NIMService, the pinned image, the HPA, the status read;
  - unit (`images/model-onboard/test_onboard.py`): the oci onboarding, with a registry token
    challenge;
  - envtest (`internal/controller/modelpool_nim_test.go`, the ModelPool webhook tests) with the
    NIMService CRD vendored: Ready, the NIMService, serving under baseModel, the refusals.
- M67 (`test/e2e/m67_nim_test.go`, `[gpu]`, on the GKE serving lane with `WITH_NIM=1` and the NGC
  Secrets):
  - a NIM image onboards with a verified digest;
  - its pool serves on one L4, running that digest;
  - a chat completion comes back from the NIM and through the router.

  Passed on 2026-11-28 with `nvcr.io/nim/meta/llama-3.1-8b-instruct:1.15.5` on a Spot L4
  ([live lanes](../lanes/live-gke-lanes.md#m67--a-nim-on-one-l4-2026-11-28)).
