# Schedule serving pods with Volcano or KAI Scheduler

A `ModelPool` serves a model from pods: a Ray cluster for `serving.mode: RayService`, a Deployment
for `Standalone`. Two schedulers can place them:

- **Volcano** (the default on the kind lane, `volcano.enabled`): Ray pools gang-schedule through
  one Volcano Queue. Standalone pools use the default scheduler.
- **[KAI Scheduler](https://github.com/kai-scheduler/KAI-Scheduler)** (`kai.enabled`): both kinds
  of pool go to KAI, each tenant's in its own queue, with its GPUs held to the tenant's `maxGPUs`.

KubeRay runs one batch scheduler per install, so a cluster runs one or the other. The chart
refuses `kai.enabled` together with `volcano.enabled`. Fine-tune builds are unaffected: Kueue
admits them either way ([pipeline-classes.md](pipeline-classes.md)).

## What KAI adds

- **Gang scheduling for Ray pools.** KubeRay puts the pool's queue on every Ray pod. KAI makes the
  Ray cluster one PodGroup, the head and `autoscaling.minReplicas` workers together, and places
  all of them or none.
- **Standalone pools on the same scheduler.** Their pods get `schedulerName: kai-scheduler` and
  the queue label, so a GPU is shared out by the same queues whatever serves on it.
- **A queue per tenant.** Each Tenant gets a KAI Queue, `tenant-<name>`, under the chart's
  `kai.parentQueue`:
  - its GPU quota and limit are `quotas.maxGPUs`, and 0 means none, as for the tenant's Kueue
    queue;
  - CPU and memory are unbounded.

  A pool in a namespace whose Workspace names the tenant schedules there. A pool outside any
  tenant uses `kai.queueName`. The Tenant's `KAIQueueReady` condition reports its queue, and a
  queue deleted or edited by hand is put back.

  A pool waits, with `Serving` reason `KAIQueueNotReady`, rather than fall back to a queue its
  tenant's limits do not hold:
  - while its queue does not exist, for example a Workspace naming a Tenant not yet made;
  - when its namespace's Workspaces name two tenants.

  It moves on its own when a Workspace binds its namespace later.
- **Why a pool is not running.** When the scheduler cannot place a pool's pods, the pool's
  `Serving` condition says `Unschedulable`, with the scheduler's own message. Under KAI it names the
  queue and the limit, for example:

  ```
  OverLimit: tenant-acme quota has reached the allowable limit of GPUs. Limit is 0 GPUs,
  currently 0 GPUs allocated and workload requested 1 GPUs.
  ```

  This works under any scheduler, the default one included. A disaggregated pool serves only once
  its prefill replicas are ready too, and a blocked prefill Deployment says why the same way.

## Turn it on

On the kind lane:

```bash
WITH_KAI=1 hack/kind/bootstrap.sh
```

On a cluster that runs the platform:

```bash
hack/kind/install-kai.sh
```

```bash
helm upgrade agentidp charts/agent-idp -n agentidp-system --reuse-values --set kai.enabled=true --set volcano.enabled=false --set kai.parentQueue=agentidp --set kai.queueName=agentidp-serving
```

`install-kai.sh` installs KAI at `KAI_VERSION` (`hack/versions.env`) and switches KubeRay to it
(`batchScheduler.name=kai-scheduler`). Back to Volcano:

```bash
KUBERAY_BATCH_SCHEDULER=volcano hack/kind/install-kai.sh
```

```bash
helm upgrade agentidp charts/agent-idp -n agentidp-system --reuse-values --set kai.enabled=false --set volcano.enabled=true
```

Running pods keep the scheduler that placed them. The pools move on their own:

- A Standalone pool's Deployment rolls straight away, since its pod template changes.
- A Ray pool's queue label is in its pod templates as well as on the RayService. KubeRay copies a
  RayService's labels to a Ray cluster only when it makes one, so a changed queue changes the
  cluster spec. KubeRay then makes a new Ray cluster in the new queue and retires the old one once
  the new one serves (its zero-downtime upgrade).

| Value | Default | |
|---|---|---|
| `kai.enabled` | `false` | serving pods on KAI |
| `kai.parentQueue` | `agentidp` | the top of the platform's queues; the chart creates it |
| `kai.queueName` | `agentidp-serving` | pools outside a tenant; the chart creates it |

`PlatformInventory` lists `kai-scheduler` (its scheduler, `kai-scheduler-default` in `kai-scheduler`).

## Things to know

- **Serving pods need quota, not only headroom.** KAI treats a Deployment's pods as
  non-preemptible: they schedule only within a queue's quota, never over it. That is why the
  platform's queues give CPU and memory a quota of -1 (unbounded), and a tenant's GPUs a quota
  equal to its limit.
- **Every pod is labelled.** A pod on KAI without a queue label lands in KAI's own
  `default-queue`, whose quota is 0, and never schedules. The platform labels every pool pod.
  Workloads of your own on KAI need the label too.
- **KAI's webhooks touch only KAI's pods.** They match `schedulerName: kai-scheduler` only, so
  stopping KAI never blocks other pods. KAI's pods themselves wait until it is back.
- **GPU sharing.** `hardware.fractional: kai` with a `gpuFraction` puts a Standalone pool on a
  share of a whole GPU that KAI divides itself ([gpu-hardware.md](gpu-hardware.md#sharing-a-gpu)).
  It needs NVIDIA's container toolkit on the GPU nodes (the GPU Operator) and KAI's
  `admission.gpuFractionRuntimeClassName` at its runtime class (`nvidia`, KAI's default). M66b checks it
  on the GKE serving lane with `GPU_MODE=kai`: two pools on halves of one L4, and a third held
  (passed 2026-11-28).
- **The Ray gang's size** is the head plus `minReplicas` workers: KAI v0.19 reads the worker
  group's `minReplicas` when Ray's in-tree autoscaling is on.

Gate: M66, on kind with `WITH_KAI=1`:

- a tenant's Ray pool gang-schedules through KAI in the tenant's queue;
- a pool asking for a GPU its tenant's queue does not have stays Pending, and its status carries KAI's `OverLimit` reason. KAI looks for a node with GPUs before it reads a queue's limit, so on a cluster without GPUs the spec has a worker advertise one (an extended resource on the node's status), and removes it after.

M12e's Volcano Ray spec skips while KubeRay runs KAI, and M66 while it runs Volcano.
