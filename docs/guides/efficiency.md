# Find idle and mis-sized capacity

The platform can judge what runs on it and say what is idle or the wrong size: model pools, sandboxed
agents, sandbox services, accelerators and the clusters of a fleet. It writes one `EfficiencyReport`
for each, with the finding, the numbers behind it, what it costs, and a patch where one field fixes it.

It recommends and changes nothing unless you ask twice: see [Let it apply](#let-it-apply). It is off by
default.

## Turn it on

```bash
helm upgrade agentidp charts/agent-idp -n agentidp-system --reset-then-reuse-values \
  --set operator.env.efficiency.enabled=true \
  --set operator.env.costProvider=opencost \
  --set operator.env.costAddress=http://opencost.opencost.svc:9003
```

Only the operator restarts. Each pool's NetworkPolicy then also admits Prometheus, which needs no
restart of the pool. Leave out the two cost values for reports without money.

| Setting (`operator.env.…`) | Default | What it does |
|---|---|---|
| `efficiency.enabled` | `false` | Turns the evaluator on |
| `efficiency.interval` | `15m` | How often everything is judged; at least `10s` |
| `efficiency.idleWindow` | `24h` | How long something must do nothing to be idle; also the window prices are averaged over |
| `efficiency.sizingWindow` | `168h` | How much history a size is judged on |
| `efficiency.apply` | `false` | Lets owners have idle findings applied; see [Let it apply](#let-it-apply) |
| `costProvider`, `costAddress` | empty | `opencost` or `kubecost`, and the URL of its API |
| `prometheusAddress`, `prometheusNamespace` | the chart's `monitoring` Prometheus | Where usage comes from; the address `none` judges without it |

Durations are Go's: `168h`, not `7d`. Both windows are at least `1m`. Prometheus must keep at least the
sizing window. Opt one object out with the annotation `platform.agentidp.io/efficiency: ignore`, which
also removes its report.

To turn it off, set `efficiency.enabled=false`. The reports stay as they were last written; remove them with:

```bash
kubectl delete efficiencyreports --all -A
```

## Prices: OpenCost

[OpenCost](https://github.com/opencost/opencost) is the default cost source. The platform does not
install it, except on the kind lane:

```bash
WITH_OPENCOST=1 hack/kind/bootstrap.sh
```

`hack/kind/install-opencost.sh` shows the values used there. Two things to know:

- Its custom prices are per hour, not per month.
- It samples Prometheus every five minutes by default, so a very short window reads low. At the default
  windows the error is under 1%. The lane, whose windows are minutes, samples every minute.

## Prices: Kubecost

The platform never installs [Kubecost](https://www.ibm.com/products/kubecost), which is commercial. If you
run one, point the operator at its frontend:

```bash
helm upgrade agentidp charts/agent-idp -n agentidp-system --reset-then-reuse-values \
  --set operator.env.efficiency.enabled=true \
  --set operator.env.costProvider=kubecost \
  --set operator.env.costAddress=http://kubecost-frontend.kubecost.svc:9090
```

Checked on a kind lane with chart 3.3.2 (`hack/lanes/install-kubecost.sh`), which showed:

- **Licence:** it installed without an account, a licence key or a sign-in, and calls itself the free tier.
  That tier covers up to $100,000 of spend in 30 days, on any number of clusters
  ([AWS's comparison for version 3](https://docs.aws.amazon.com/eks/latest/userguide/cost-monitoring-kubecost-bundles.html)).
- **Prices come late.** The first came 17 minutes after the install. After that Kubecost reads new data
  every one to two hours. It has no prices for an `idleWindow` shorter than that much of the time.
- **It counts whole hours, or whole days for a window of a week.** Asked for 60 minutes it gave 85. The
  operator divides by the time the answer covers, so the hourly price is right; the hours it is averaged
  over are not exactly the window's.
- **Its API has no sign-in** by default and shows every namespace's cost: keep it inside the cluster.
- **It sends telemetry** to its vendor by default: `telemetry.enabled: false` stops that.

Keep Kubecost's Actions off for namespaces this operator manages. In version 3 they resize container
requests, resize resource quotas and turn namespaces down. The operator puts its own values back on its
next reconcile, so the two would fight. Actions are off by default
(`kubecostProductConfigs.actions.enabled`), but the cluster controller that carries them out is installed:
`clusterController.enabled: false` leaves it out.

## Scrape the pool pods

Requests, queues and saturation come from the engines' own metrics, and engine pods carry no scrape
annotation. Add the job in `hack/kind/prometheus-model-pools.yaml` to your Prometheus. It finds pods by
the label `platform.agentidp.io/model-pool` and must leave the labels `namespace` and `pod` on the series.
On a RayService pool it must read Ray's metrics port (8080), never the Serve port (8000): there are no
metrics on 8000, and a request there counts as traffic and can start a pool that is at zero.
GPU figures need [dcgm-exporter](https://github.com/NVIDIA/dcgm-exporter), and requests of sandbox
services and agents need the kubelet's cAdvisor metrics. The size of a warm pool needs agent-sandbox's
controller scraped, whose Service does not ask for it:
`kubectl -n agent-sandbox-system annotate service agent-sandbox-controller prometheus.io/scrape=true prometheus.io/port=8080`. The exporter that GPU Operator 26.7 installs has new names
for its series (`DCGM_FI_DEV_GPU_UTIL_RATIO`, `DCGM_FI_DEV_FB_USED_BYTES`); the operator reads those and
the older ones.

## Read a report

```bash
kubectl get efficiencyreports -A
kubectl -n team-a get efficiencyreport modelpool-qwen -o yaml
```

A report is named `<kind>-<name>` and lives beside its object; those of cluster-scoped objects live in
the operator's namespace. The console has the same list under **Efficiency**, and so does
`GET /api/v1/efficiency`.

- `status.findings` are the open findings, the most valuable first, at most eight.
- `evidence` holds the numbers a finding rests on. `confidence` is `High`, `Medium` or `Low`.
- `firstObserved` is when the state began, or when the finding was first made.
- `monthlySavings` is US dollars for a 730-hour month, and absent when the cost is not known.
- `patch` is a JSON merge patch for the object in `spec.targetRef`. Read it, then apply it:

```bash
kubectl -n team-a patch modelpool qwen --type merge -p \
  "$(kubectl -n team-a get efficiencyreport modelpool-qwen -o jsonpath='{.status.findings[0].patch}')"
```

The finding goes at the next cycle if it no longer holds.

`status.costPerMillionTokens`, on a model pool, is what a million tokens read or written cost over the idle
window. Ollama and NIM pools have none: their tokens are not counted here.

## Compare a pool with an external price

Name a model that LiteLLM knows a price for on the pool, one that would do the same job:

```bash
kubectl -n team-a annotate modelpool qwen platform.agentidp.io/compare-model=gpt-small
```

The report then has `CostlierThanExternal` when the pool costs over 1.3 times what that model would have
charged for the same input and output tokens. The price is the one in LiteLLM's own list, or the
`input_cost_per_token` and `output_cost_per_token` you set on the model there. Whether the other model
answers as well, and may see the data, is for you to judge.

## Let it apply

Three findings only stop what nobody uses, and the next request starts it again: `IdlePool` where it has a
patch, `IdleWarmPool` and `IdleSandboxTime`. The operator applies them itself when both of these are set:

1. `operator.env.efficiency.apply=true`, by whoever runs the platform.
2. The annotation `platform.agentidp.io/efficiency: apply` on the ModelPool or ManagedAgent, by its owner.

- **Once each.** What was applied is recorded on the object, in the annotation
  `platform.agentidp.io/efficiency-applied`: when, and the patch that undoes it. A finding on record is not
  applied again, so the operator does not fight you or a Git repository that puts the old value back.
  Delete the record to allow it again.
- **You are told.** An `EfficiencyApplied` Event has the patch. `EfficiencyNotApplied` says why the API
  refused it.
- **Never** a `Low` confidence finding, a finding from a cycle in which a source did not answer, an object a
  hub placed here, or anything read from a report.
- **`IdleSandboxTime` shortens how long an idle sandbox lives.** Files outside its workspace go with it.

To undo one:

```bash
kubectl -n team-a patch modelpool qwen --type merge -p "$(kubectl -n team-a get modelpool qwen \
  -o jsonpath='{.metadata.annotations.platform\.agentidp\.io/efficiency-applied}' | jq -c .IdlePool.undo)"
```

## The findings

"Idle window" and "sizing window" are the two settings above. Savings are the target's hourly cost over
the idle window, times 730, times the share named here.

| Finding | Fires when | Evidence | Patch | Saving |
|---|---|---|---|---|
| `IdlePool` | A pool that has served for the idle window completed no request in it, and read or wrote no token. Without a request counter: its GPUs were under 5% busy (confidence `Medium`, `Low` on a shared card) | `requests` or `gpuUtil`, `readyFor`, `replicas` | `scaleToZero: true`, `minReplicas: 0`. None for a pool that cannot scale to zero ([which can](modelpool-autoscaling.md)): delete it if it is not needed | with a patch, all of its replicas' cost |
| `CostlierThanExternal` | The pool names a model to compare with, and cost over 1.3 times what that model charges for the same tokens in the idle window | `costPerMillionTokens`, `externalCostPerMillionTokens`, `externalModel` | none: move the traffic, or give the pool more of it | the difference |
| `OverProvisionedReplicas` | The most requests running and waiting at once in the sizing window fit in fewer replicas than `minReplicas`, at `targetQueueDepth` each | `peakConcurrent`, `targetQueueDepth`, `minReplicas`, `recommendedMinReplicas` | the lower `minReplicas`, never under 1 | the replicas given back |
| `UnderProvisioned` | Requests waited for more than 10% of the sizing window with the pool at `maxReplicas` | `waitingFraction`, `maxReplicas`, `costIncrease` | `maxReplicas` + 1 | none: it costs more |
| `OversizedAccelerator` | A whole card's memory peaked at 45% or less in the sizing window | `gpuMemPeak` | half a card (`fractional`, `gpuFraction: "0.5"`) for a pool on one GPU whose class the inventory shows shared by time-slicing, MPS or, for a Standalone pool, KAI; otherwise none: pick a smaller class | half of the GPU cost, where there is a patch |
| `IdleSandboxTime` | An agent's sandboxes ran for at least a seventh of the sizing window, and sat idle for 70% or more of that; and either `ttlSeconds` is over 900, or the agent has one sandbox that its idle timeout only replaces (`hibernation: Delete`, the default) | `runningHours`, `activeHours`, `idleShare`, `ttlSeconds` | `ttlSeconds: 900`; where the sandbox is replaced, `hibernation: Suspend` with `ttlSeconds` of at most 900. The next request then waits for the sandbox to start | the idle time it gives back |
| `IdleWarmPool` | An agent keeps `warmReplicas` and had no session in the sizing window | `sessionsSeen`, `warmReplicas` | `warmReplicas: 0`; the first session then waits for a sandbox | not known: warm sandboxes are not priced |
| `OversizedWarmPool` | Fewer sandboxes were claimed in the busiest five minutes of the sizing window than `warmReplicas` keeps | `claimsInFiveMinutes`, `warmReplicas`, `recommendedWarmReplicas` | the lower `warmReplicas` | not known: warm sandboxes are not priced |
| `UndersizedWarmPool` | Over 10% of the sandboxes claimed found the warm pool empty and had to start | the same, `coldShare` and `costIncrease` | the higher `warmReplicas`, at most doubled | none: it costs more |
| `OversizedRequests` | A sandbox service, or an agent that sets `sandbox.resources`, needs over 30% less CPU or memory than it requests: 95th percentile of CPU, peak of memory, plus 20% | the request, the use and the recommendation, for each | the recommended requests | the CPU and memory given back |
| `UndersizedRequests` | It needs over 30% more than it requests | the same, and `costIncrease` | the recommended requests; raise a lower limit too | none: it costs more |
| `IdleAcceleratorCapacity` | Accelerators of a class have been requested by nothing for the idle window | `class`, `allocatable`, `requested`, `idleFor` | none: remove a node, or let the node pool scale down | their share of the cluster's idle GPU cost |
| `MissingRuntimeOverhead` | Sandboxes have run for the idle window under a RuntimeClass that declares no overhead | `runtimeClass`, `measuredPerPod` where measured | none: set `overhead.podFixed` on the RuntimeClass | none |
| `IdleCluster` | No agent has been placed on a FleetCluster for the sizing window | `placedAgents`, `emptyFor` | none: remove it from the fleet, or place agents on it | none |

A pool that is idle gets `IdlePool` only; the other pool rules need traffic to judge.

## Why a report has no finding

`Evaluated` is `True` when the target was judged, and found well if there is no finding. When it is `False`:

| Reason | Meaning | What to do |
|---|---|---|
| `WindowNotElapsed` | The target has not been ready, or measured, for long enough. An agent's own sandbox restarts do not count against it | Wait. After the feature is turned on, sandbox services wait one sizing window from the first usage seen |
| `NoTrafficSignal` | Prometheus has neither a request count nor a GPU utilization for the pool's pods | Add the scrape job; see the coverage table for engines without a counter |
| `NoUtilizationSource` | Nothing measures the target: no usage store for an agent, no usage series for a service, or a service run by an external provider | Turn metering on, or scrape cAdvisor |
| `SourceUnavailable` | Prometheus, the cost source or the usage store did not answer. The findings are from the last time it did | Look at the operator's log, which names the source |

## Coverage

| What | Findings | Signal | Proven |
|---|---|---|---|
| vLLM pool, Standalone | `IdlePool` (a patch only [with the KEDA HTTP add-on](modelpool-autoscaling.md#standalone-scaling-to-zero)), `OverProvisionedReplicas`, `UnderProvisioned`, `OversizedAccelerator` | vLLM metrics; dcgm-exporter for GPUs | kind, vLLM on CPU: `IdlePool`, `OverProvisionedReplicas` and its patch (M68b), `IdlePool` applied by the operator (M70); a real A40 (`hack/gpu-gate`): `IdlePool`, `OversizedAccelerator`; `UnderProvisioned` on test data only |
| vLLM pool, RayService | the same, and `IdlePool` always with a patch | the same | kind, Ray with a stand-in model on a simulated GPU (M68c): `IdlePool` and its patch, `OversizedAccelerator` |
| SGLang pool | those of a Standalone vLLM pool | SGLang metrics; dcgm-exporter for GPUs | a real A40 (`hack/gpu-gate`): `IdlePool`, `OversizedAccelerator`; the others on test data only |
| Pool on an `aibrix` class | those of a Standalone vLLM pool, `IdlePool` never with a patch | the same | kind, AIBrix with vLLM on CPU (by hand): `IdlePool`, `OverProvisionedReplicas` |
| Pool on a `nim` class | `IdlePool` (no patch) and `OversizedAccelerator`, from the GPU only | dcgm-exporter; the NIM's own metrics are not read | not verified |
| Ollama pool | `IdlePool` and `OversizedAccelerator`, from the GPU only | dcgm-exporter; Ollama has no request metrics | a real A40 (`hack/gpu-gate`): both |
| Sandboxed agent | `IdleSandboxTime`, `IdleWarmPool` | the platform's own metering | kind: `IdleSandboxTime` and its patch (M68), `IdleWarmPool` applied by the operator (M69) |
| Warm pool of an agent | `OversizedWarmPool`, `UndersizedWarmPool` | agent-sandbox's own metrics | kind (M69): `OversizedWarmPool`; `UndersizedWarmPool` on test data only |
| Agent that sets `sandbox.resources` | `OversizedRequests`, `UndersizedRequests` | cAdvisor | kind (M69): `OversizedRequests`; `UndersizedRequests` on test data only |
| Pool that names a model to compare with | `CostlierThanExternal` | vLLM or SGLang metrics, the cost source, LiteLLM's prices | kind, vLLM on CPU, OpenCost and a made-up price (M68b) |
| Sandbox service | `OversizedRequests`, `UndersizedRequests` | cAdvisor | kind (M69): `OversizedRequests`; `UndersizedRequests` on test data only |
| Accelerators | `IdleAcceleratorCapacity` | none: nodes, pods, ResourceSlices | kind, a simulated GPU (M68c) |
| Runtime classes | `MissingRuntimeOverhead` | none; cAdvisor for the measured figure | kind (by hand) |
| Fleet clusters | `IdleCluster` | none: the hub's placements | kind, hub and one OCM member (by hand); M23k covers the copies, on OCM and on Karmada |

External providers (a model API, a hosted sandbox) have nothing here to size.

**No finding has been proven on a Kubernetes node with a real GPU.** A simulated GPU is a kind node that
advertises one card, and a file that serves the exporter's series. The names and units of the metrics are
real: they were read on an NVIDIA L4, outside Kubernetes, from vLLM (alone and in Ray), SGLang and
dcgm-exporter. Not seen there are the `namespace` and `pod` labels that the exporter adds on a node. The GPU
findings need them, so check for them on your own `DCGM_FI_DEV_GPU_UTIL_RATIO` series first.

On a card that pods share by time-slicing or MPS, dcgm-exporter 4.9 with `--kubernetes-virtual-gpus`
measures a pod by its processes on the node. For that it needs `hostPID: true` and
`--kubernetes-enable-pod-uid`, both off by default; without them it says every such pod used 0. The
platform treats a sharing pod that held no GPU memory as not measured, so an Ollama or NIM pool on a
shared card has no idle finding until you turn both on. vLLM and SGLang pools count requests and are not
affected.

`hack/gpu-gate/gate.sh` runs the rules on a real card without a node, in a rented container: vLLM, Ollama
and SGLang serve in turn, the real dcgm-exporter names their pods (a stand-in answers for the kubelet),
and the findings are made from what Prometheus scraped. It proves no scheduling, no device plugin and no
GPU let go at zero.

## A fleet

Turn the feature on at each OCM member as above, and at the hub. After each cycle a member copies its
reports into its own namespace on the hub, as `<kind>-<namespace>-<name>` with `spec.cluster` set, so
`kubectl get efficiencyreports -A` on the hub, the console and the API show the whole fleet. The hub
adds `IdleCluster`.

- An agent the hub placed on a member is judged there, not on the hub.
- A member's report is what the member says. The hub shows it and decides nothing from it. Who operates
  the member comes from the hub's own FleetCluster.
- A member writes to its own namespace only, with the identity OCM gave its reporter.
- A member that is switched off, or cannot reach the hub, leaves its last copies there.
- A Karmada member cannot write to the hub, so only its reports about agents the hub placed there
  arrive. They travel in the agent's status (`status.reportedEfficiency`), and the hub keeps each as
  `managedagent-<name>.<cluster>` beside the agent. Its reports about pools, nodes and itself stay on
  the member. A report goes when the agent leaves that cluster or is deleted.

## gVisor

The platform runs sandboxes under gVisor (`runsc`, RuntimeClass `gvisor`). For this feature that means:

- **Usage is read per pod, not per container.** gVisor runs containers in the sandbox's own cgroup, and
  the containers' series read zero. Dashboards that filter on `container!=""` see nothing for these pods.
- **`MissingRuntimeOverhead`** asks you to declare what the sandbox itself uses, so the scheduler counts
  it. Set it on the RuntimeClass, with figures measured on your nodes:

  ```yaml
  apiVersion: node.k8s.io/v1
  kind: RuntimeClass
  metadata: {name: gvisor}
  handler: runsc
  overhead:
    podFixed: {cpu: 50m, memory: 64Mi}   # an example, not a measurement
  ```

- **GPU sandboxes under gVisor are not offered.** gVisor's `nvproxy` supports a fixed list of GPUs and
  drivers, does not yet scope GPUs allocated through DRA, and would need its own field and admission
  rules here. See [deferred.md](../roadmap/deferred.md).

## Limits

- **An agent has a price only if its sandbox requests CPU or memory.** OpenCost prices a pod by its requests
  or its containers' use, and gVisor reports no use per container. Give the namespace a `LimitRange` with a
  `defaultRequest`, or the finding carries no saving.
- With `warmReplicas`, each new sandbox has a new name and only the current ones are priced, so the saving
  reads low.
- Prices from OpenCost read low until it has recorded a whole idle window.
- Cost is joined by pod. A target whose pods come and go within the idle window is under-priced.
- A pool's peak is the sum of its replicas' peaks, which can be higher than the pool's own. The
  recommended `minReplicas` is then on the safe side.
- An engine that hangs and completes no request looks idle.
- `OversizedAccelerator` needs an engine that takes only the memory it needs. A Standalone vLLM pool does:
  its cache has a fixed size. SGLang and RayService engines reserve most of the card when they start, so
  they never look oversized.
- Two sandbox services of one flavor in one namespace are not sized once one of their sandboxes has finished.
- `IdleCluster` looks at placed agents only. A member that runs only builds sent to it by MultiKueue
  looks empty.
- The cost source's answer may be up to 16 MiB, about 7,000 pods in one window. Beyond that the reports
  say `SourceUnavailable`.
- Evidence such as `idleFor` changes every hour until it caps, and each change is a write.

Gates: M68 (`make e2e-fast`), M68b and M68c (`make e2e-nightly`, need `WITH_OPENCOST=1`), M69 and M70
(`make e2e-nightly`) and M23k (`make e2e-fleet`).
