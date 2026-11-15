# Serving classes

A `ServingClass` names how a `ModelPool` is served beyond its engine, the way a `SandboxClass`
names where an agent's harness runs. A pool names one in `spec.serving.className`; a pool that names
none is served as before. The first provider is [AIBrix](https://github.com/vllm-project/aibrix):
its controllers load LoRA adapters into vLLM at run time and scale a pool with their own autoscaler.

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

## How this is tested

- envtest (`internal/controller/servingclass_controller_test.go`, the ModelPool webhook tests) with
  AIBrix's CRDs vendored: Ready, the Deployment's wiring, ModelAdapters, router registration and
  removal, the PodAutoscaler in place of the HPA, the CEL and admission rules.
- M61 (`test/e2e/m61_serving_class_test.go`, nightly): real vLLM on CPU with Qwen2.5-0.5B and a
  public LoRA onboarded into the model store; the adapter loads and answers through the router, an
  agent naming it answers through the gateway, a PodAutoscaler takes the replica count, and removing
  the adapter unloads it and its route.
