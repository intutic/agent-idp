# RL builds on OpenRL

A `ModelBuild` of method `openrl` runs a reinforcement-learning loop you write against
[OpenRL](https://github.com/openrl-dev/openrl), a self-hosted server for the Tinker training API,
and publishes the LoRA adapter it trains as a `ModelArtifact`.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: rl, namespace: team-a}
spec:
  method: openrl
  base: {artifactRef: base}            # a ModelArtifact whose source is a Hugging Face repo
  rl:
    image: registry.example/team-a/rl-loop@sha256:...
    command: [python, loop.py]         # always given: the image's entrypoint is not read
    args: [steps=200]
  exports:
  - {format: lora, target: vllm-dynamic-lora}
  pipelineRef: aidp-rl-openrl
```

## What runs

The ClusterWorkflowTemplate `aidp-rl-openrl` runs two steps in the pipelines namespace:

1. **The loop.** One pod: your image as its main container, and an OpenRL server
   (`images/openrl`, CPU single-process mode, built from upstream at `OPENRL_VERSION`) as a
   native sidecar that starts, and is ready, first. The server loads the base from Hugging Face
   and keeps its checkpoints on a volume of the workflow.
2. **The export.** The newest adapter your loop saved is uploaded to the build's export 0, which
   becomes the ModelArtifact `<build>-export-0` and verifies itself like any other.

## Your loop

- Reach the server at `TINKER_BASE_URL` (also `OPENRL_BASE_URL`), `http://127.0.0.1:8000`. Any
  Tinker client works; `TINKER_API_KEY` is set, and checked by nothing.
- Train with `create_lora_training_client(base_model=...)` on the build's base, then save with
  `save_state(name)`. The newest save is exported; the loop must make at least one.
- Rewards and environments are yours: they run in your loop. A loop that needs sandboxes can use
  a [SandboxService](trueforge.md#the-platform-as-trueforges-sandbox).
- The image needs a POSIX shell (`command` and `args` run through `sh -c`, each quoted).

## Why the server is reachable only from its pod

OpenRL authenticates no one, and `save_state` / `load_state` accept any path. Pipelines of every
tenant share one namespace, and a NetworkPolicy cannot say "pods of the same workflow", so the
server binds to the pod's loopback: only the loop beside it reaches it. Its root filesystem is
read-only; only its volume and `/tmp` are writable. The pod gets no service-account token
either (the pipelines' account may write any workflow's task results): only Argo's own init and
wait containers get one.

## Limits

- **One GPU at most.** The server runs single-process: on CPU by default (fp32; Qwen2.5-0.5B
  with a LoRA needs about 4 GiB, chart value `workflowTemplates.openrl.serverResources`, and
  upstream's two-step tiny RL loop takes about three minutes on kind, the download included), or
  on one NVIDIA GPU with the `server-gpu` target of `images/openrl` as `serverImage`,
  `nvidia.com/gpu: 1` in `serverResources.limits`, and the GPU nodes' taint in
  `workflowTemplates.openrl.tolerations`. OpenRL's cluster mode (two or more GPUs and DRA) is not
  wired.
- **One base per build.** A server holds one base model.
- **A restart loses the run.** Sessions live in the server's memory; only saved checkpoints
  survive, on a volume that goes with the workflow.
