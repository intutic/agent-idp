# Route a self-hosted model through the Gateway

A `ModelPool` serves a model on its own replicas: vLLM, SGLang or Ollama in `serving.mode:
Standalone`, or Ray Serve. By default, the model router (LiteLLM) calls the pool through the pool's
Service, which spreads connections round-robin.

With `routing.mode: InferencePool`, the router calls the pool through the shared Gateway instead.
The Gateway asks llm-d's endpoint picker which replica should take each request. The picker reads
every replica's `/metrics` and scores it by:

- queue depth;
- KV-cache use;
- prefix-cache hits, so a conversation's next turn lands where its prompt is already cached.

This is the Gateway API Inference Extension's `InferencePool`, served by agentgateway.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: qwen, namespace: my-team}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-artifact
  autoscaling: {minReplicas: 2, maxReplicas: 2}
  serving: {mode: Standalone, engine: vllm}     # vllm or sglang
  routing:
    mode: InferencePool
    endpointPicker:
      failureMode: FailOpen                     # the default
```

## What the operator creates

All of these are owned by the pool and deleted with it:

- the `InferencePool`, selecting the pool's serving pods on the engine port;
- the endpoint picker: a Deployment, Service, plugin ConfigMap, ServiceAccount, and a read-only Role
  on the pool's pods and InferencePools. It runs one active replica, because its prefix-cache
  state is in memory;
- NetworkPolicies:
  - the gateway proxy may call the picker (gRPC 9002) and the replicas;
  - the picker may resolve DNS, read the replicas' metrics, and reach the API server (by the chart's
    `networkPolicy.apiServerEgress` rule);
- the pool's route on the Gateway at `/models/<namespace>/<pool>/`;
- an API-key policy on that route, with a key minted for the pool and handed to the model router.
  The Gateway is reachable from any namespace; the pool stays reachable only from the router, as it
  is through its Service.

## Switching modes

The router keeps calling the Service until the Gateway path is whole:
- the picker is Ready;
- the InferencePool and the route are accepted;
- the key policy is attached.

`InferencePoolRouted` says what is still missing, and `Serving` stays True throughout. Switching
back to `Service` deletes everything above and points the router at the Service again. Agents pinned
to the pool keep answering through either switch.

## When the picker is down

| `failureMode` | Gateway behaviour |
|---|---|
| `FailOpen` (default) | Sends the request to any ready replica. A picker outage costs only smart placement. |
| `FailClose` | Refuses the request until the picker is back. |

Both were measured on agentgateway 1.6.0 with llm-d-router v0.11.0 and again with v1.0.0 (2026-10-20,
the picker scaled to zero under a Serving pool): FailOpen kept answering 200, FailClose answered 500.

## A weighted canary

A second pool can take a share of a pool's traffic:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: qwen-next, namespace: my-team}
spec:
  baseModel: qwen-0.5b-next
  artifactRef: qwen-next-artifact
  serving: {mode: Standalone, engine: vllm}
  routing:
    mode: InferencePool
    canaryOf: {modelPoolRef: qwen, weightPercent: 10}
```

The primary's route then splits its requests 90/10 across the two InferencePools. The canary also
answers to the primary's model name: vLLM serves both, which is why a canary is vLLM-only.

The split starts only once the canary is Serving. `CanaryRouted` on the primary reports it.

A pool has one canary at a time. Two pools naming the same primary are a conflict, which the primary
reports and does not route.

Promote the canary by giving the primary the canary's artifact and removing `canaryOf`.

## Request priorities

A pool can declare request priorities that the endpoint picker enforces when the pool is
saturated:

```yaml
  routing:
    mode: InferencePool
    objectives:
    - {name: critical, priority: 10}
    - {name: batch, priority: -1}
```

- **What it renders.** One llm-d `InferenceObjective` per entry on the pool's InferencePool
  (`<pool>-<name>`), and one model in the router per entry (`pool-<ns>-<pool>-<name>`, listed in
  `status.objectives`). Each model is the pool's upstream with every request naming the objective
  in llm-d's `x-llm-d-inference-objective` header.
- **Using one.** An agent sets `spec.model.objective: critical` with its `modelPoolRef`; its model
  calls then go to that objective's model. An objective the pool does not declare leaves the agent
  waiting with `ModelPoolObjectiveNotFound`. A request that names none has priority 0.
- **What the picker does with them.** When the pool is saturated it serves higher priorities
  first and refuses negative ones (sheddable) with 429 or 503. Unsaturated, every request is served.
- **What it needs.** llm-d's InferenceObjective CRD, which the bootstraps install with the router
  release (`LLM_D_ROUTER_VERSION`). Without it, a pool that declares objectives fails its reconcile
  and says so.

Verified by M36b (nightly) on the kind lane's vLLM CPU: both objectives' models serve, and the
picker counts each objective's requests at its priority (its `llm_d_epp_request_total` metric).
What it then does under saturation is llm-d's and is not yet seen live: a CPU replica batches every
request the lane can send without queueing any, so the picker never counts it saturated. That check
runs on a GPU lane (see `docs/roadmap/deferred.md`).

The picker serves its metrics on port 9090 without a token check: checking tokens would need the
picker's ServiceAccount to review them cluster-wide. Its NetworkPolicy admits no one to that port,
so reading the metrics takes port-forward rights or a NetworkPolicy of your own.

## Prefill/decode disaggregation (built, not yet run on GPUs)

A pool can split its replicas into prefill and decode, llm-d's P/D:

```yaml
  hardware: {accelerator: gpu-l4, count: 1}
  serving:
    mode: Standalone
    engine: vllm
    disaggregation: {prefillReplicas: 1, decodeReplicas: 1}
  routing: {mode: InferencePool}
```

- **What it renders.** A prefill Deployment (`<pool>-prefill`, vLLM on 8000) and the pool's usual
  Deployment as the decode one: vLLM moves to 8200 behind llm-d's routing sidecar on 8000
  (`ghcr.io/llm-d/llm-d-router-disagg-sidecar`, `PD_SIDECAR_IMAGE`). Both run vLLM with
  `--kv-transfer-config {"kv_connector":"NixlConnector","kv_role":"kv_both"}` and carry
  `llm-d.ai/role` (prefill, decode). One InferencePool selects both; its endpoint picker runs
  llm-d's P/D profile (`disagg-profile-handler`, `prefix-based-pd-decider`): a request whose prompt
  is not mostly cached already is prefilled on a prefill replica and decoded on a decode replica,
  which pulls the KV cache over NIXL.
- **Which pools.** Admission requires `serving.mode: Standalone`, engine `vllm`, `routing.mode:
  InferencePool` and a GPU `hardware`, and refuses `autoscaling.maxReplicas` above one: the two
  replica counts are the sizing. Each replica gets `hardware`'s GPUs, so the smallest pool needs two.
  It pays off for prompt-heavy load on GPUs with RDMA or NVLink between them.
- **Switching.** Dropping `disaggregation` deletes the prefill Deployment and returns the decode
  one to a plain replica, in place.

**Not yet run live.** Rendering, admission and the switch are tested (unit and envtest). The live
check needs two GPUs (GPUS_ALL_REGIONS is 1 on the project). With two:
`hack/serving/bootstrap-serving-gke.sh` with two L4 nodes; apply the pool above with a real model;
wait for `Serving` and `InferencePoolRouted`; send a long prompt through the router and check, in
the picker's logs, that the request ran the `prefill` and `decode` profiles, and in the decode
sidecar's logs, that it fetched the KV cache over NIXL.

## Limits

- `routing.mode: InferencePool` needs `serving.mode: Standalone` with engine `vllm` or `sglang`. Ray
  Serve routes its own replicas, and Ollama exports no metrics for the picker to read.
- The Gateway must be enabled (`agentgateway.enabled`). Without it the pool reports
  `GatewayNotConfigured` and stays on its Service.
- `routing.objectives` needs `routing.mode: InferencePool`: the picker is what enforces them.
- Versions: Gateway API Inference Extension v1.6.2 (`inference.networking.k8s.io/v1`), agentgateway
  1.6.0, llm-d-router v1.0.0 (`hack/versions.env`).
