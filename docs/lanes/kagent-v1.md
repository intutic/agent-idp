# kagent 1.0 lane — what running the v1alpha3 path live taught us

A second kind cluster, `agentidp-kagent-v1`, bootstrapped on 2026-09-23 with

```bash
CLUSTER_NAME=agentidp-kagent-v1 KAGENT_API_VERSION=v1alpha3 hack/kind/bootstrap.sh
```

runs Agent Substrate 0.2.0-beta5, kagent 1.0.0-alpha2 and this operator on its `v1alpha3` path.
The gate is `make e2e-kagent-v1` (`test/e2e/m4b_kagent_v1_test.go`). The dev cluster stays on
kagent 0.10.x; the two kagent versions cannot share a cluster (single served CRD version, no
conversion), which is why this is a lane of its own.

## What the gate proves

| Spec | Result (2026-09-23) |
| --- | --- |
| Declarative ManagedAgent → `AgentTemplate` + `Harness` + v1alpha3 `ModelConfig`, `HarnessReady=True/AgentTemplateReady`, endpoint is the gateway URL | pass, template Ready in ~40 s from apply |
| Custom harness refused as `KagentBYOContractIncompatible` | pass |
| `message/send` through our gateway answered by the mockllm echo; one `AgentInstance` per contextId; ending a session deletes its instance and the router answers 410 | pass |
| Agent Runtime Contract ARC-1..8 through the gateway (the same checker M25 runs for the other harness shapes) | pass; every MUST held on the first run, the two SHOULDs after finding 7 below |

## Found live, in order

1. **Substrate needs beta certificate APIs on the control plane.** Its pods crash-looped on a
   plain kind cluster. `hack/kind/kind-kagent-v1.yaml` enables `ClusterTrustBundle`,
   `ClusterTrustBundleProjection` and `PodCertificateRequest` plus the
   `certificates.k8s.io/v1beta1` runtime config; `bootstrap.sh` selects it automatically under
   `KAGENT_API_VERSION=v1alpha3`.
2. **A WorkerPool per agent namespace.** kagent resolves a Harness's `substrate.workerPoolRef` in
   the *AgentTemplate's* namespace: `WorkerPool "e2e-m4b/kagent-default" not found` while
   kagent's own pool sat in `kagent/`. Every namespace that hosts kagent-1.0 agents needs its own
   Substrate `WorkerPool` (and a credential-provider namespace policy). The gate creates one
   gVisor worker by hand from kagent's pool spec; the platform does not automate this yet.
3. **The instance owns the context.** Forwarding the client's `contextId` in the A2A message is
   rejected (`message context does not match AgentInstance`). The bridge omits it on the way in
   and restores the client's value on the way out; the `AgentSession` is what ties the two.
4. **Unary `SendMessage` returns a bare Task.** It comes back `submitted` with no output, and a
   later `GetTask` still carries none. The bridge uses `SendStreamingMessage` and folds the event
   stream (Task → StatusUpdate → ArtifactUpdate) into one v0.3 result; the reply arrives as an
   artifact, surfaced as `status.message` too so a client that reads only the status sees it.
5. **Credential injection works over plain `http://`.** The ModelConfig's key never reaches the
   actor; Substrate's egress gateway (`atenet-egress`) adds it by hostname, and LiteLLM on
   `:4000` accepted the injected key on plain HTTP — so an in-cluster LiteLLM front does not need
   TLS for this path.
6. **The Go ADK streams its chat completions, and LiteLLM fake-streams a non-streaming upstream
   as one empty delta.** Every turn completed with no text: `SESSION_ROUTER_DEBUG=1` showed
   `submitted → working → completed` with no artifact, and a probe through LiteLLM showed
   `data: {"delta":{},"finish_reason":"stop"}` then `[DONE]`. Root cause was `images/mockllm`
   ignoring `stream: true`. It now emits OpenAI-style SSE (`chat.completion.chunk` role, content,
   finish+usage, `[DONE]`), and the echo appeared. Any OpenAI-compatible backend placed behind
   kagent 1.0 must implement streaming for real.

7. **ARC-7/ARC-8 came back `-32600`.** The ext-proc stamps a session only onto a parseable
   `message/send`, so an unknown method or a malformed body reached the session router with no
   headers and got its generic "no session" error. The router now answers those the way the agent
   would (`-32601`, `-32700`) and keeps `-32600` for a `message/send` that lost its headers. This
   applies to every session-routed agent, not just kagent 1.0.

## Recorded gaps (unchanged by the lane)

- Per-session metering attribution (M9): the model call leaves the actor through kagent's egress
  gateway, not our guardian, so LiteLLM sees the ModelConfig's key, never a session header.
- No per-agent NetworkPolicy or SPIFFE identity attaches to a Substrate actor.
- Only `message/send` is bridged; `message/stream` returns JSON-RPC `-32601`.
- Making v1alpha3 the default still needs Substrate on every cluster and M23 spoke, per-namespace
  WorkerPools/credential policies, and an Agent Runtime Contract decision on a gRPC binding
  without env credentials. See [kagent-v1-mapping.md](../roadmap/kagent-v1-mapping.md).

## Teardown

```bash
kind delete cluster --name agentidp-kagent-v1
```
