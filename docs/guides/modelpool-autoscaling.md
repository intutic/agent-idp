# Autoscaling a self-hosted model

A `ModelPool` scales its replicas between `spec.autoscaling.minReplicas` and `maxReplicas`. How
depends on its `serving.mode`:

| `serving.mode` | What scales it | On what |
|---|---|---|
| `RayService` | Ray Serve's own autoscaler (rendered into `serveConfigV2`) | queued requests per replica (`targetQueueDepth`) |
| `Standalone`, `autoscaling.metric: CPU` (the default) | a HorizontalPodAutoscaler the operator renders on the serving Deployment | average CPU utilization (`targetCPUUtilizationPercentage`, default 80) |
| `Standalone`, `autoscaling.metric: QueueDepth` | a KEDA ScaledObject the operator renders on the serving Deployment | the engine's waiting and running requests per replica (`targetQueueDepth`) |

Either kind can scale to zero: a Standalone pool needs [the KEDA HTTP add-on](#standalone-scaling-to-zero).

To find pools whose floor or ceiling does not fit their traffic, see [efficiency.md](efficiency.md).

## RayService

Ray Serve adds and removes the model's replicas, and Ray's autoscaler, in the cluster's head pod, adds
and removes the worker pods they run on.

- **Scaling to zero.** With `scaleToZero` true (the default) and `autoscaling.minReplicas: 0`, an idle
  pool loses its last replica after Ray Serve's idle time (10 minutes) and its worker pod, with its GPU,
  about a minute later. The head pod stays. The next request waits for a worker pod and the model load.
  The chart turns off LiteLLM's five-minute refresh of token limits, because Ray Serve starts replicas
  again for any request, that one too. A LiteLLM you run yourself needs
  `disable_model_info_refresh: true` in its `general_settings`.
- **`scaleToZero: false`** runs the cluster without Ray's autoscaler: the worker pods stay at
  `minReplicas`.
- **Under a default deny.** The operator lets the KubeRay operator reach the pool's dashboard (8265) and
  Serve port (8000), and the head reach the API server, by the chart's `networkPolicy.apiServerEgress`.
  If KubeRay does not run in `kuberay-system`, set `operator.env.kuberayNamespace`.
- **New limits reach a running cluster.** KubeRay reads `minReplicas` and `maxReplicas` only when it
  makes a Ray cluster, so the operator sets a later change on the cluster itself. Volcano and KAI size
  the pool's gang from the same `minReplicas` ([serving-schedulers.md](serving-schedulers.md)).

## Standalone

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: qwen, namespace: team-a}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-artifact
  autoscaling: {minReplicas: 1, maxReplicas: 3, targetCPUUtilizationPercentage: 60}
  serving: {mode: Standalone, engine: vllm}
```

- **When there is an HPA.** The pool gets one, named after its Deployment (`<pool>-standalone`),
  only when `maxReplicas` is above `max(minReplicas, 1)`. Otherwise the Deployment runs that many
  replicas and there is no HPA.
- **Who sets replicas.** With an HPA, the operator stops applying `spec.replicas` and the HPA owns
  it. On the switch, the operator first hands the current count to a separate field manager
  (`agentidp-replicas-handoff`), so the Deployment doesn't drop to one replica before the HPA's
  first scale.
- **Turning it off.** Lowering `maxReplicas` back to the floor deletes the HPA, and the operator
  applies the floor again.
- **Metrics.** The HPA reads the cluster's resource metrics API, so it needs metrics-server. The
  kind bootstrap installs metrics-server (`METRICS_SERVER_CHART_VERSION`, `--kubelet-insecure-tls`
  for kind's self-signed kubelets); GKE ships its own.
- **Shared cache.** A pool with an HPA can run up to `maxReplicas` pods at once. So admission
  refuses a `ReadWriteOnce` model cache when `maxReplicas` is above one, just as it does for
  `minReplicas`.
- **Routing.** Scaling works with `routing.mode: InferencePool` too. The endpoint picker sees new
  replicas through the InferencePool's selector as soon as they are ready.

## Standalone, scaling to zero

A Standalone pool has nothing of its own to wake it, so by default it keeps one replica. With
[KEDA](https://keda.sh) and its [HTTP add-on](https://github.com/kedacore/http-add-on) in the cluster it
can stop when idle, GPU included:

```bash
helm upgrade --install http-add-on kedacore/keda-add-ons-http --version 0.16.0 -n keda
helm upgrade agentidp charts/agent-idp -n agentidp-system --reset-then-reuse-values \
  --set operator.env.kedaHTTPNamespace=keda
```

**This applies to every Standalone pool with `minReplicas: 0` and `scaleToZero: true`, and both are the
defaults.** Before you turn it on, set `minReplicas: 1` on the pools that must answer at once.

- **How it works.** LiteLLM calls the pool through the add-on's interceptor, which names the pool in the
  header `X-Agentidp-Pool`. While the pool is at zero the interceptor holds the request, KEDA starts a
  replica, and the request goes on once the replica is ready. Five minutes after the last request the
  pool stops again.
- **What the operator renders.** An `InterceptorRoute` and a `ScaledObject`, both named after the
  Deployment. Requests at the interceptor scale the pool toward `targetQueueDepth` each, beside its own
  `metric`. The pool is allowed to stop only after it has served once and LiteLLM calls it through the
  interceptor (condition `ScaleToZeroRouted`).
- **Its agents stay Ready.** `Serving` stays `True` with the reason `ScaledToZero`, then `Waking`. A pool
  that has not come up after ten minutes is no longer `Serving`.
- **The first request waits for the model to load**, which can take minutes. Give the pool a
  `storage.cache`, or it downloads the model each time. LiteLLM's and the agent's own timeouts still apply.
- **Only the router's calls count.** `status.servingEndpoint` is the pool's own Service: a pod that calls
  it directly finds nobody while the pool sleeps, and does not keep it awake (except on `QueueDepth`,
  which sees the engine's queue).
- **Who may call the interceptor.** It can reach every tenant's pool and trusts the header, so the chart
  adds a NetworkPolicy that admits its own LiteLLM only, whatever `networkPolicy.enabled` says. Your CNI
  must enforce it. If the interceptor has other callers, or you run LiteLLM elsewhere, add a policy that
  admits them.
- **At most 100 requests are held** for a pool by one interceptor; more get `503`.
- **Not for** pools on a `ServingClass`, disaggregated pools, and `routing.mode: InferencePool`: they keep
  their replicas.

To go back, set `scaleToZero: false` on the pool, or empty `kedaHTTPNamespace`. The pool starts a replica,
and LiteLLM calls it directly once it serves. Until then requests still pass the interceptor, so leave the
add-on installed until every pool serves.

## Queue depth

On CPU (the kind lane's vLLM) the engine's utilization follows its load closely. On GPUs it does
not: a GPU replica is saturated long before its CPU is, and the queue tells. `autoscaling.metric:
QueueDepth` scales on the engine's own queue instead:

```yaml
  autoscaling: {minReplicas: 1, maxReplicas: 4, targetQueueDepth: 4, metric: QueueDepth}
  serving: {mode: Standalone, engine: vllm}
```

- **What it renders.** A KEDA `ScaledObject` named after the Deployment, in place of the HPA. Its
  Prometheus trigger sums the pool's waiting and running requests (vLLM's
  `vllm:num_requests_waiting` and `vllm:num_requests_running`; SGLang's `sglang:num_queue_reqs`
  and `sglang:num_running_reqs`, with `--enable-metrics` added), and KEDA holds that at
  `targetQueueDepth` per replica. KEDA runs an HPA of its own for it (`keda-hpa-<pool>-standalone`),
  with the same five-minute scale-down window. Replicas are handed over as with the CPU HPA.
- **What it needs.** KEDA and Prometheus, which are upstream prerequisites, not part of the chart.
  The kind and GKE bootstraps install both (`KEDA_VERSION`, `PROMETHEUS_CHART_VERSION`: the
  prometheus-community chart, server only, in `monitoring`). Prometheus finds the engine's pods by
  their `prometheus.io/scrape` annotations, which the operator stamps on a QueueDepth pool's pods,
  and the pool's NetworkPolicy admits Prometheus's namespace to the serving port. Elsewhere, point
  the operator at yours: chart `operator.env.prometheusAddress` and `prometheusNamespace`.
- **Which pools.** Admission accepts it only for `serving.mode: Standalone` with engine `vllm` or
  `sglang`: Ray Serve scales on its own queue already, and Ollama exports no queue metric. Without
  KEDA installed, the pool's reconcile fails and says so.
- **Switching.** Changing `metric` swaps the ScaledObject and the HPA, each deleted when the other
  takes over.

Verified by M37b (nightly) on the kind lane's vLLM CPU: six clients hold the queue above two per
replica, KEDA adds the second replica, and the pool returns to one once the load stops. Also run
on a GKE Spot L4 on 2026-10-24 (vLLM's GPU image, `hardware: {accelerator: gpu-l4}`): KEDA asked
for the second replica about 30 seconds into the load, it waited Pending for a second GPU the
lane does not have while the first kept serving, and the pool returned to one replica after the
load stopped ([live-gke-lanes.md](../lanes/live-gke-lanes.md#m37b--queue-depth-scaling-on-one-l4-2026-10-24)).

## ManagedAgent `spec.replicas`

The ManagedAgent scale subresource drives nothing today. It worked on kagent 0.10, which ran an
unsandboxed agent as a Deployment; support for 0.10 was removed on 2026-10-23. Every runtime now
scales per session or runs off the platform:

- an agent sandbox, or one sandbox per session with `sandbox.scope: session`;
- a kagent 1.0 instance per session, sized by the Substrate WorkerPool;
- an External agent.

So `status.replicas` is 0, `status.selector` is empty, and admission warns when
`spec.replicas` is not 1.

Verified by M37 (nightly): vLLM CPU replicas scale 1 → 2 under load, keep that count through the
pool's reconciles, and return to 1 once the load stops.
