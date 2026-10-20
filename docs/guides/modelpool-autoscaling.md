# Autoscaling a self-hosted model

A `ModelPool` scales its replicas between `spec.autoscaling.minReplicas` and `maxReplicas`. How
depends on its `serving.mode`:

| `serving.mode` | What scales it | On what |
|---|---|---|
| `RayService` | Ray Serve's own autoscaler (rendered into `serveConfigV2`) | queued requests per replica (`targetQueueDepth`) |
| `Standalone` | a HorizontalPodAutoscaler the operator renders on the serving Deployment | average CPU utilization (`targetCPUUtilizationPercentage`, default 80) |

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
  replicas and there is no HPA. A Standalone pool never scales to zero.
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

## Why CPU and not queue depth

On CPU (the kind lane's vLLM) the engine's utilization follows its load closely. On GPUs, queue
depth or KV-cache use would track load better. That needs a custom-metrics adapter (Prometheus
Adapter or KEDA) serving vLLM's `vllm:num_requests_waiting`, which the platform doesn't install.
An HPA you write yourself against that metric works on the same Deployment, as long as the pool's
`maxReplicas` equals its floor so the operator renders none of its own.

## ManagedAgent `spec.replicas`

The ManagedAgent scale subresource works only on kagent 0.10, which runs an unsandboxed agent as a
Deployment. There, `status.replicas` and `status.selector` report that Deployment, so an HPA on the
ManagedAgent drives it. Every other runtime scales per session or runs off the platform:

- an agent sandbox, or one sandbox per session with `sandbox.scope: session`;
- a kagent 1.0 instance per session, sized by the Substrate WorkerPool;
- an External agent.

On those, `status.replicas` is 0, `status.selector` is empty, and admission warns when
`spec.replicas` is not 1.

Verified by M37 (nightly): vLLM CPU replicas scale 1 → 2 under load, keep that count through the
pool's reconciles, and return to 1 once the load stops.
