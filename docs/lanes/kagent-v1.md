# kagent 1.0 lane — what running the v1alpha3 path live taught us

First run on 2026-09-23 as a second kind cluster, `agentidp-kagent-v1`; since 2026-09-24 this is
the dev cluster's own shape (`hack/kind/bootstrap.sh` defaults to it). The original invocation:

```bash
CLUSTER_NAME=agentidp-kagent-v1 KAGENT_API_VERSION=v1alpha3 hack/kind/bootstrap.sh
```

ran Agent Substrate 0.2.0-beta5, kagent 1.0.0-alpha4 and this operator on its `v1alpha3` path.
Since 2026-10-20 the lane runs kagent 1.0 (1.0.0-alpha16, alpha17 from 2026-10-23, the 1.0.0 release with Substrate 1.0.0
from 2026-11-11, and 1.0.1 from 2026-12-01; Substrate 0.6.0-alpha3 before that), installed by
kagent's own CLI (`hack/kind/install-kagent-v1.sh` fetches it checksum-verified and passes this
platform's values). The 1.0 kinds are now `api.kagent.dev/v1alpha3`, readiness is the `Agent`'s,
and a conversation is a kagent Session; see the top of
[kagent-v1-mapping.md](../roadmap/kagent-v1-mapping.md). Findings 3 and the AgentInstance wording
below are from alpha4. Found live on the move (2026-10-21):

- **A tenant WorkerPool needs kagent's two pool labels.** An alpha16 ActorTemplate selects workers
  on `kagent.dev/worker-pool-name` and `kagent.dev/worker-pool-namespace`, and Substrate registers
  workers with their pool's labels. Without them every golden snapshot fails with "no worker has
  room for the actor" and the Agent stays `ActorTemplatePending`. `substrate.BuildWorkerPool` sets
  both.
- **A byo runtime must be given the control plane's address.** kagent's runtime app keeps the task
  store over gRPC and refuses to start without `ControlPlaneURL`, which kagent compiles into the
  runtime config's `runtime.control_plane_url` (`KAGENT_CONFIG_JSON` before 1.0.0; the bootstrap
  bundle since). arc-kagent-bridge passes it on; before that,
  every byo golden actor crashed (`GoldenActorCrashed`).
The gate is `make e2e-fast` (M4b) (`test/e2e/m4b_kagent_v1_test.go`). Until 2026-10-23 the
operator could also render for kagent 0.10.x (`KAGENT_API_VERSION=v1alpha2`, M4); that path is
removed, and the operator now refuses to start with any `KAGENT_API_VERSION` but `v1alpha3` or
unset. The two kagent versions could never share a cluster (single served CRD version, no
conversion), which is why this began as a lane of its own.

## What the gate proves

| Spec | Result (2026-09-23) |
| --- | --- |
| Declarative ManagedAgent → `AgentTemplate` + `Harness` + v1alpha3 `ModelConfig`, `HarnessReady=True/AgentTemplateReady`, endpoint is the gateway URL | pass, template Ready in ~40 s from apply |
| A Custom image and a HarnessClass harness with `sandbox.enabled: false` run as kagent byo Harnesses through arc-kagent-bridge, answer in kagent's task, call a RemoteMCPServer tool, and bill each session's own key (M33) | see "byo Harnesses" below |
| `message/send` through our gateway answered by the mockllm echo; one `AgentInstance` per contextId; ending a session deletes its instance and the router answers 410 | pass |
| Agent Runtime Contract ARC-1..8 through the gateway (the same checker M25 runs for the other harness shapes) | pass; every MUST held on the first run, the two SHOULDs after finding 7 below |

## Found live, in order

1. **Substrate needs beta certificate APIs on the control plane.** Its pods crash-looped on a
   plain kind cluster. `hack/kind/kind-dev.yaml` enables `ClusterTrustBundle`,
   `ClusterTrustBundleProjection` and `PodCertificateRequest` plus the
   `certificates.k8s.io/v1beta1` runtime config; `bootstrap.sh` uses it unless `KIND_CONFIG` names another.
2. **A WorkerPool per agent namespace.** kagent resolves a Harness's `substrate.workerPoolRef` in
   the *AgentTemplate's* namespace: `WorkerPool "e2e-m4b/kagent-default" not found` while
   kagent's own pool sat in `kagent/`. Every namespace that hosts kagent-1.0 agents needs its own
   Substrate `WorkerPool` and its own entry in the credential-provider namespace policy. Since
   2026-09-24 the **Workspace reconciler** provisions both when a namespace is bound to a Tenant
   (`internal/controller/workspace_controller.go`): the pool copies kagent's own pool shape, and the
   policy — verified live to be ConfigMap `ate-system/k8s-credential-provider-namespace-policy`,
   key `namespace-policy.yaml`, `policies: [{"allowedNamespaces":["ns"],"atespace":"ns"}, …]` — is
   merged under the operator's own field manager, with the provider Deployment re-pinned by a hash
   annotation. The harness facet says `WorkerPoolMissing` (create a Workspace) instead of leaving
   kagent's ResolvedRefs failure to be found. Substrate labels worker pods
   `ate.dev/worker-pool=<pool>` and reports the same in `status.selector`.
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

## byo Harnesses (M33, 2026-09-29)

`test/e2e/m33_kagent_byo_test.go`: a Custom harness-echo image and a LangGraph HarnessClass, both with
`sandbox.enabled: false`, run as byo Harnesses through arc-kagent-bridge, answer in kagent's task (found again
with `GetTask`), call a RemoteMCPServer tool with the brokered token, and every metered model call names one
of the agent's sessions (the bridge adds the bearer kagent passes through). Pass, 4/4. The lane needs:

- **kind-registry.** Substrate's atelet pulls actor images itself, by digest, so `kind load` cannot reach
  them. `bootstrap.sh` runs `registry:${REGISTRY_VERSION}` as `kind-registry` on the kind network
  (`localhost:5001` from the host), installs Substrate with atelet
  `--localhost-registry-replacement=kind-registry:5000` (`ATELET_LOCAL_REGISTRY`), and pushes
  `LOCAL_REGISTRY_IMAGES` (harness-echo and harness-langgraph) there; M33 resolves each tag's digest from it.
  The registry outlives the cluster (`--restart=always`); `docker rm -f kind-registry` removes it.
- **Found live: Python harnesses died on restore on Apple silicon.** kagent resumes each instance from the
  template's golden snapshot, and gVisor on arm64 hosts with pointer authentication restores processes with
  fresh PAC keys, so the restored CPython child died with `SIGILL` at once (google/gvisor#14856; Go binaries
  such as harness-echo are unaffected, and amd64 hosts cannot hit it). arc-kagent-bridge now supervises the
  harness: it starts a harness that died again, holds turns until it is ready, sends a turn the dead one never
  took to its replacement, and exits only on a crash loop. On such hosts a Python byo harness therefore cold
  starts after each restore; the snapshot still saves the rest of the actor's start.

## Recorded gaps (unchanged by the lane)

(`message/stream` was one of these until 2026-09-24: the session router now relays the
instance's A2A gRPC stream as server-sent events, one JSON-RPC response per event. Since
2026-09-28 it carries A2A v1.0 as well as v0.3, and the task calls: `GetTask`, `CancelTask`,
`SubscribeToTask` and their v0.3 names.)

- Per-session metering attribution (M9): the model call leaves the actor through kagent's egress
  gateway, not our guardian, so LiteLLM sees the ModelConfig's key, never a session header.
- Metering attribution is per session since Part 1 S4: the session router sends the session's own
  LiteLLM key as the A2A bearer and the ModelConfig passes it through; the spike that decided it
  (2026-09-24) sent a second LiteLLM key as the bearer and found its alias on the usage rows.
- Network isolation is per WorkerPool and namespace (the Workspace-owned NetworkPolicy over the
  pool's workers), not per agent; no SPIFFE SVID attaches to an actor — Substrate runs its own PKI
  and identity toward tools flows through the gateway's SVID (M21).
- v1alpha3 is the default since 2026-09-24 (Part 1 S1). Per-namespace WorkerPools and
  credential-policy entries come from the Workspace reconciler (S2); a Custom or class harness
  runs in agent-sandbox unless the agent says `sandbox.enabled: false`, when it runs as a kagent
  byo Harness through arc-kagent-bridge (P6, ARC §4 note, gate M33). Fleet spokes run Substrate
  where `SUBSTRATE_SPOKES` names them (`hack/fleet/bootstrap-fleet.sh`, default the EU spoke;
  `WITH_SUBSTRATE=1` on the GKE fleet and serving lanes, which need the PodCertificateRequest and
  ClusterTrustBundle APIs GKE serves only as unstable APIs), and a placed agent carries its
  namespace's Workspace, so the spoke provisions the pool itself (S7, gate M23). The rest of the
  spokes stay operator-only. See [kagent-v1-mapping.md](../roadmap/kagent-v1-mapping.md).

## Upgrading between kagent 1.0 pre-releases

**From alpha4 or earlier to alpha5 and later, rebuild the cluster.** alpha5 renamed the API group,
and `bootstrap.sh` refuses a cluster that still serves `agenttemplates.kagent.dev` on the
v1alpha3 lane. Delete the kind cluster and bootstrap again. The schema reset below covers moves
between later pre-releases.

kagent's pre-releases edit their initial database migration in place rather than adding a new
one (alpha4, [kagent#2939](https://github.com/kagent-dev/kagent/pull/2939): "Update the initial
pre-release migration in place"). A fresh install gets the new schema. An upgrade does not: the
migration counts as already applied, so the controller runs against the old tables. On the dev
cluster's move from alpha2 to alpha4 (2026-09-26) every AgentInstance stalled with `claim runtime
boundary: column e.published does not exist`, and sessions answered "session has no runtime yet".

After `hack/kind/install-kagent-v1.sh` upgrades an existing cluster to a new 1.0 pre-release, set
the old schema aside (kept, not dropped) and let the controller migrate a fresh one:

```bash
kubectl -n kagent exec deploy/kagent-postgresql -- psql -U kagent -d kagent \
  -c "ALTER SCHEMA public RENAME TO public_<old-version>" -c "CREATE SCHEMA public AUTHORIZATION kagent"
kubectl -n kagent rollout restart deploy/kagent-controller
```

kagent's instances and conversation state start over; the operator recreates an instance for
every live AgentSession.

**From a pre-release to 1.0.0, rebuild the cluster too.** 1.0.0 still edited `000001_initial.sql`
after alpha17, so the reset above applies; the dev cluster was built fresh (2026-11-11). From
1.0.0 kagent adds numbered migrations (`000002_runtime_bootstrap.sql`,
`000003_session_revert_operation.sql`) and runs a migration-immutability check in its CI, so an
upgrade between releases should migrate in place. Confirm it on the first patch upgrade: list
`go/core/pkg/migrations/core/` at both tags and check that only new files were added.

## Teardown

```bash
kind delete cluster --name agentidp-kagent-v1
```
