# GPUs for model pools

A ModelPool asks for accelerators in `spec.hardware`. The operator turns that into scheduling for
the pool's pods (the Standalone engines' Deployment, a RayService's workers).

```yaml
hardware:
  accelerator: gpu-l4   # none, gpu-l4, gpu-a100, gpu-h100, gpu-b200
  count: 1
  fractional: none      # none, timeslice, mps, mig, kai
  gpuFraction: "0.5"    # the share of one GPU: kai (required), timeslice or mps (optional)
```

To find pools whose GPUs are idle or larger than they need, see [efficiency.md](efficiency.md).

## The GPU model

A `gpu-*` value requests `count` of `nvidia.com/gpu` and a node affinity with two terms, either
of which matches:

| accelerator | GKE `cloud.google.com/gke-accelerator` | GPU Operator `nvidia.com/gpu.product` |
|---|---|---|
| gpu-l4 | nvidia-l4 | NVIDIA-L4 |
| gpu-a100 | nvidia-tesla-a100, nvidia-a100-80gb | NVIDIA-A100-SXM4-40GB, -SXM4-80GB, -PCIE-40GB, NVIDIA-A100-80GB-PCIe |
| gpu-h100 | nvidia-h100-80gb, nvidia-h100-mega-80gb | NVIDIA-H100-80GB-HBM3, NVIDIA-H100-PCIe, NVIDIA-H100-NVL |
| gpu-b200 | nvidia-b200 | NVIDIA-B200 |

A pool naming a model no node has stays Pending, and its pod's events say why. The pods also
tolerate the `nvidia.com/gpu` taint GPU nodes carry. TPUs are refused: no engine here runs on them.

## Sharing a GPU

`fractional` runs the pool on one share of a GPU (count must be 1). The cluster sets up the
sharing; the field selects nodes that have it:

- `timeslice`: GKE node pools with `gpu-sharing-strategy=time-sharing`, or GPU Operator nodes
  with time-slicing (`nvidia.com/gpu.sharing-strategy=time-slicing`). No memory isolation between
  the pods on a GPU: an engine claims the whole GPU unless given `gpuFraction`, and vLLM then
  refuses to start beside another (its free-memory check against `--gpu-memory-utilization`,
  0.9 by default). With `gpuFraction`, vLLM gets it as `--gpu-memory-utilization` and SGLang
  scales its memory fraction by it; a NIM cannot be told a share and is refused. The same applies
  to `mps`.
- `mps`: GKE's `gpu-sharing-strategy=mps`, or the GPU Operator's MPS. The pod gets `hostIPC`,
  which MPS clients need (and which OpenShift's restricted SCC does not allow).
- `mig`: a MIG slice. GKE nodes with a `gpu-partition-size`, or GPU Operator nodes on the
  `single` MIG strategy. On GPU Operator nodes any slice size matches, since the product label
  names the profile.
- `kai`: [KAI Scheduler](serving-schedulers.md) shares whole GPUs itself, no node setup:
  `gpuFraction` of one GPU per pod, from 0.001 to 0.999. The pod requests no `nvidia.com/gpu` and
  carries KAI's `gpu-fraction` annotation; KAI reserves the GPU with a pod of its own and places
  shares on it until they add up to one. It needs:
  - serving pods on KAI (the chart's `kai.enabled`), and a Standalone pool. A RayService is
    refused: Ray counts a worker's GPUs from its `nvidia.com/gpu` limit, which a shared pod lacks.
    A NIM takes a share only where KAI caps GPU memory (below): it sizes its engine to the whole
    GPU it sees.
  - NVIDIA's container toolkit on the GPU nodes (the GPU Operator): KAI hands a shared pod its GPU
    through `NVIDIA_VISIBLE_DEVICES` and gives it the `nvidia` RuntimeClass, whose runtime acts on
    that variable. GKE's own device plugin is not enough; the GKE lane's `GPU_MODE=kai` installs
    the GPU Operator as NVIDIA documents for GKE.

  GPU memory, by KAI's `global.gpuSharingMode`, which the chart's `kai.gpuSharingMode` must match:
  - `HamiCore` caps each share's memory at its share. KAI sets the cap, and HAMi's
    [kai-resource-isolator](https://github.com/Project-HAMi/KAI-resource-isolator) preloads
    HAMi-core into the pod to enforce it: CUDA reports the share as the whole GPU, and an
    allocation past it fails with CUDA's out-of-memory error. Engines size themselves as on a
    GPU of their own, and a NIM pool may take a share. vLLM also takes the share's fraction of its
    default batch of 256 sequences (`--max-num-seqs`, at least 8): its sampler's warm-up needs
    batch x vocabulary memory beyond what it leaves free of a small share. The GKE lane's `GPU_MODE=kai` installs it
    (`KAI_GPU_SHARING_MODE`, default `HamiCore`). On COS nodes, whose `/usr` is read-only, set the
    isolator's `paths.containerVgpuMount` to `/home/kubernetes/bin/nvidia/vgpu` (its host and
    container path both).
  - `NonMemoryEnforced` (KAI's default) caps nothing, so each engine is held to its share by its
    flags: vLLM gets `--gpu-memory-utilization` at the share, SGLang's `--mem-fraction-static` is
    scaled by it. An engine that outgrows its share takes memory from the pods beside it, and a
    NIM pool on a share reports `UnsupportedOnNIM`.

## Allocating GPUs by DRA

With `operator.env.gpuAllocation: dra` the operator claims GPUs from NVIDIA's DRA driver instead
of the device plugin. Each Standalone pool gets a ResourceClaimTemplate `<pool>-gpu`: `count`
devices of DeviceClass `gpu.nvidia.com`, the model selected by its `productName`. The pods carry
the claim instead of an `nvidia.com/gpu` count, and no node affinity. Under DRA a shared GPU
(`fractional`) and a RayService pool report `Serving` False, `UnsupportedHardware`: GKE's DRA
shares no GPU, and Ray counts GPUs from the device plugin's resource.

## On an agent

`ManagedAgent.spec.model.hardware` is optional: the pool's hardware serves the agent. When an
agent sets it and it differs from its pool's, admission warns.
