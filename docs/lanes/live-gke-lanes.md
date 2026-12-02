# Live GKE lanes — what real clusters proved that kind could not

Two lanes were run against real Google Kubernetes Engine clusters on 2026-09-20. Both were torn
down the same session; every cluster was created for the lane and deleted immediately after.
Costs landed around $2, well under the $10–15 (M20) and $10–20 (M23) ceilings — the M20 lane
turned out to need no GPU at all (see below).

## Before running either lane again

Both lanes were shaped by the project's own limits as much as by the work, and a future lane
will hit the same walls:

- **Global CPU quota.** `CPUS_ALL_REGIONS` was 12 with roughly half already used, which is why
  the fleet ran on three single-node `e2-standard-2` clusters (6 vCPUs, exactly what was free).
  Anything larger needs an increase first — `gcloud alpha quotas preferences create` against
  `compute.googleapis.com`, or the Quotas page in the console. Check what is actually free
  before sizing a lane, not after a cluster fails to create.
- **Regional address quota.** The project's busiest region had its `IN_USE_ADDRESSES` quota
  (4) fully consumed by unrelated workloads, and GKE nodes take an external address by default.
  Build lanes in a region you are not already using, which is also the safer choice: it keeps a
  throwaway lane away from anything that matters.
- **Release channels.** GKE no longer accepts `--release-channel=None` for new customers; pass
  a real channel (`regular`) or cluster creation fails outright.
- **Regional SSD quota.** `SSD_TOTAL_GB` in the busiest region (250 GB) was already over-consumed
  (325 GB) by unrelated workloads, so any pd-balanced or pd-ssd boot disk fails to create there.
  Boot the default pool from pd-standard and a G2 node from Hyperdisk Balanced, which is metered
  separately (G2 does not take pd-standard). Found on the M8b lane, 2026-09-23.
- **Private nodes when addresses are short.** When `IN_USE_ADDRESSES` leaves fewer free
  addresses than nodes, create the cluster with `--enable-private-nodes` behind a Cloud NAT
  made for the lane (one auto-allocated address). GKE 1.35 then turns authorized networks ON
  with an empty allowlist, and the public endpoint times out from the workstation until the
  workstation's IP is added at create time — `hack/serving/bootstrap-serving-gke.sh` does both.
- **The single GPU slot.** `GPUS_ALL_REGIONS` is 1 (a raise to 2 was denied automatically,
  twice). Anything else in the project holding a GPU, including a dev VM a scheduler keeps
  alive, blocks a GPU lane until it is stopped for the lane's duration.
- **Billing.** Both lanes were blocked for a while by a closed billing account. That failure
  surfaces as a 403 from the GKE API, not as anything about billing, so check
  `gcloud billing accounts list` first if cluster creation is refused.

## M23 — the fleet across three real regions

The kind lane runs the hub and both spokes as three kind clusters on one Docker network, so the
klusterlet reaches the hub at an internal address. That leaves two things unproven: whether a
spoke can register with a hub over the public internet, and whether placement works when the
clusters are genuinely in different regions.

| Role | Cluster | Region | ManagedCluster |
| --- | --- | --- | --- |
| hub | `aidp-m23-hub` | `us-west1-b` | — |
| spoke (EU) | `aidp-m23-eu` | `europe-west1-b` | `agentidp-spoke-eu` |
| spoke (US) | `aidp-m23-us` | `us-east1-b` | `agentidp-spoke-us` |

Each was a single-node `e2-standard-2` cluster — 6 vCPUs total, which was all the free quota the
project had (a `CPUS_ALL_REGIONS` limit of 12, with unrelated workloads holding the rest). The
operator image was cross-built for `linux/amd64` and pushed to a throwaway Artifact Registry
repository; the hub ran a reduced profile (`hack/fleet/gke-hub-values.yaml`: webhooks and
cert-manager on, everything a *placed* agent never touches off, since a placed ManagedAgent
short-circuits into `reconcilePlaced` and reconciles no facet on the hub).

**Result: the M23 gate passed 4 of 4 specs in 109 seconds, unchanged.** Both spokes registered
over the public internet (`JOINED=True, AVAILABLE=True`), the EU-resident agent was placed only
on the EU spoke, a residency change re-placed it to the US spoke, the spoke's own phase fed back
to the hub, and the contradicting placement was denied at admission.

The gate needed one change to run on both lanes: the spoke kubeconfig context prefix is now
`FLEET_CONTEXT_PREFIX` (default `kind-`, `gke-` here). The ManagedCluster names are identical on
either lane, so nothing else in the test moved.

### M23b — cluster isolation on the same lane (2026-09-22)

`bootstrap-fleet-gke.sh` gained the tenant-reserved spoke (`aidp-m23-acme` in `europe-west1-b`,
ManagedCluster `agentidp-spoke-acme`, ClusterSet `tenant-acme`, claim `tenant.agentidp.io=acme`).
The full lane is now four clusters; the quota still had exactly 6 free vCPUs, so this run used
the three the M23b gate needs — hub, EU spoke, reserved spoke — by overriding `SPOKES`, and did
not re-run M23's US re-placement spec (unchanged code path, 4/4 earlier the same day on kind).

| Role | Cluster | Zone | ManagedCluster | ClusterSet | claims |
| --- | --- | --- | --- | --- | --- |
| hub | `aidp-m23-hub` | `us-west1-b` | — | — | — |
| shared spoke | `aidp-m23-eu` | `europe-west1-b` | `agentidp-spoke-eu` | `agentidp-fleet` | jurisdiction `EU` |
| reserved spoke | `aidp-m23-acme` | `europe-west1-b` | `agentidp-spoke-acme` | `tenant-acme` | jurisdiction `EU`, tenant `acme` |

**Result: the M23b gate passed 5 of 5 specs in 51 seconds**, the same specs that passed on the
kind fleet. The Tenant reported `agentidp-spoke-acme` as its reserved cluster before any agent
existed; the unplaced agent, the agent placed into `agentidp-fleet`, and another tenant's agent
naming `tenant-acme` were all denied at admission; the tenant's agent reached only the reserved
spoke although the shared EU spoke matched it on jurisdiction; deletion withdrew it. Both spokes
registered over the public internet as before. The clusters and the throwaway registry
repository were deleted after the run.

```sh
PROJECT=<project> IMAGE_TAG=m23b \
  SPOKES="aidp-m23-eu:europe-west1-b:agentidp-spoke-eu:EU:eu-west aidp-m23-acme:europe-west1-b:agentidp-spoke-acme:EU:eu-west:acme" \
  hack/fleet/bootstrap-fleet-gke.sh
FLEET_KUBECONFIG=$KUBECONFIG FLEET_CONTEXT_PREFIX=gke- E2E_SKIP_MANAGER_BUILD=true \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus="M23b:"
```

Reproduce with [`hack/fleet/bootstrap-fleet-gke.sh`](../../hack/fleet/bootstrap-fleet-gke.sh),
then:

```sh
export KUBECONFIG=<the lane kubeconfig>
FLEET_KUBECONFIG=$KUBECONFIG FLEET_CONTEXT_PREFIX=gke- E2E_SKIP_MANAGER_BUILD=true \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus="M23: fleet"
```

### Fleet v2 on the same lane (2026-10-22)

Re-run after Fleet v2 (hub-decided placement from FleetCluster records, full per-cluster status,
the version guard): hub `aidp-m23-hub` (`us-west1-b`), spokes `aidp-m23-eu` and `aidp-m23-acme`
(`europe-west1-b`) and `aidp-m23-us` (`us-east1-b`), one `e2-standard-2` node each (8 vCPUs; the
project's CPUS_ALL_REGIONS was raised from 16 to 24 for it). Each control plane admitted only the
runner's address, and the hub also admitted the three spokes' node addresses.

**Result: 22 of 22 specs passed (M23, M23b, M23c, M23d, M23f) in 18 minutes.** All three spokes
joined over the public internet. The reporter add-on registered on each and full conditions came
back to the hub. Each spoke's operator version reached its FleetCluster through the
`operator-version.agentidp.io` claim. The specs proved:
- write access to FleetClusters is limited to `agentidp-fleet-admin`;
- an outdated spoke stops taking new agents;
- a stopped reporter turns the hub's view of that spoke's conditions to `ReportStale`;
- a change to the spoke's own jurisdiction table reached the hub;
- deleting a FleetCluster withdrew its agents.

Not run here: M23a (it needs the full platform on the hub) and the Substrate spec. GKE has no
Karmada lane; Karmada and the mixed lane run on kind. The clusters and the throwaway registry were
deleted after the run.

```sh
PROJECT=<project> IMAGE_TAG=fleetv2 hack/fleet/bootstrap-fleet-gke.sh
KUBECONFIG=$FLEET_KUBECONFIG FLEET_CONTEXT_PREFIX=gke- E2E_SKIP_MANAGER_BUILD=true CERT_MANAGER_INSTALL_SKIP=true \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus='M23:|M23b:|M23c:|M23d:|M23f:'
```

## M20 — KAITO: what the lane found, and the shape `kaito-rag` was then built in

**Update 2026-09-25 (row 2, M20c).** `kaito-rag` is a real provider now — `pkg/memory/kaitorag`
— built in exactly the shape the findings below bound: one RAGEngine per MemoryBinding in the
binding's namespace, no `spec.compute`, `embedding.local.modelID: BAAI/bge-small-en-v1.5`, and
MemoryClass admission (CEL) refusing `embeddingEndpoint` and any other `embeddingModel`/`dimension`
for this provider, so `status.embedding` names the model that really embedded the data. memory-mcp
indexes and retrieves through the engine's own API (`/index`, `/retrieve`, `/indexes/{name}/documents`);
a NetworkPolicy admits only memory-mcp's namespace to the engine, which has no authentication of
its own. `KAITO_VERSION=v0.12.0` pins the vendored CRD and the ragengine chart the serving lane
installs with `WITH_KAITO=1` (`hack/serving/bootstrap-serving-gke.sh`); the M20c spec runs there and
skips wherever the RAGEngine CRD is not served (kind: the image is amd64-only). The allowlist widens
when a KAITO release carries the fix for the finding below on both paths. The closing lane
(2026-09-26, last section) moved the engines' vectors from KAITO's default FAISS store to Qdrant,
after finding that v0.12.0's FAISS path ranks retrieve results farthest-first.

The original lane, kept as written:

`MemoryClass.spec.provider` accepts `kaito-rag`, at the time registered as a `DeferredProvisioner`. The lane
asked one question: could that stub become a real provider? It was run against KAITO v0.12.0 on
one of the fleet clusters (reusing it rather than creating a fourth), on an ordinary
`e2-standard-2` node with **no GPU**.

Three findings, all reproduced live:

1. **KAITO's RAGEngine runs fine on GKE without a GPU, and without Azure.** The `ragengine`
   Helm chart installs as-is (its `cloudProviderName` stays at its `azure` default — the
   controller calls `GetSKUHandler()` at startup and exits if it is set to something it does not
   know, and there is no `gcp` handler). A RAGEngine that omits `spec.compute` skips node
   provisioning entirely: the pod requests `cpu: 500m, memory: 512Mi` and no `nvidia.com/gpu`.
   Indexing two documents and retrieving against them both returned 200 with sensible scores.
   The service image is large — `mcr.microsoft.com/aks/kaito/kaito-rag-service:0.12.0` is 3.35 GB
   and took 3m41s to pull.

2. **The GPU path is structurally Azure-only.** A RAGEngine with a GKE machine type is rejected
   at admission, and the error enumerates the only SKUs KAITO accepts:

   ```
   admission webhook "validation.ragengine.kaito.sh" denied the request: validation failed:
   invalid value: Unsupported instance type g2-standard-8. Supported SKUs:
   [Standard_NV36ads_A10_v5 Standard_NV72ads_A10_v5 Standard_NC24ads_A100_v4 ...]
   ```

   No GCP machine type can pass this check, so the GPU-backed shape of KAITO is not available on
   GKE at all. (v0.12.0 also dropped Turing, so the T4 the M12 lane used would be out regardless.)

3. **A remote embedding endpoint is silently ignored — this is the blocker.** A RAGEngine
   declaring `spec.embedding.remote` with a URL and an access secret comes up `Ready` and serves
   `/index` and `/retrieve` successfully. But the pod's environment is only:

   ```
   EMBEDDING_TYPE=remote
   VECTOR_DB_TYPE=faiss
   DEFAULT_VECTOR_DB_PERSIST_DIR=storage
   ```

   Neither the URL nor the secret is injected, and the service logs
   `Loading SentenceTransformer model from BAAI/bge-small-en-v1.5` — it fell back to a local
   model. The declared endpoint (deliberately an unreachable `.invalid` host) was never
   contacted, and nothing in the RAGEngine's status says so. Documents are embedded by a
   different model than the one the resource declares, and the resource reports success.

**Conclusion at the time: `kaito-rag` stays a `DeferredProvisioner`.** A governed memory provider cannot be
built on finding 3 as declared — which is why the provider that was later built pins the one embedder
the finding shows KAITO actually loads, and refuses to declare any other. Agent-IDP's whole claim about memory is that a MemoryBinding says exactly
what an agent's memory is and where it lives; a backend that accepts a declared embedder,
quietly substitutes another, and reports Ready would make that claim false in a way no condition
on our side could detect. Findings 1 and 2 bound what a future implementation could look like:
the no-`compute`, local-CPU-embedding shape is the only portable one, so a real provider would
manage RAGEngines in that shape only, and would need upstream to either inject the remote
embedding configuration or reject the remote shape outright.

Finding 3 is filed upstream as
[kaito-project/kaito#2365](https://github.com/kaito-project/kaito/issues/2365), with the
reproduction above, and a contributor opened
#2366 against it the next day. That PR no longer exists on GitHub (404 as of 2026-11-09).

That PR found a deeper cause than this lane did, and it is worth recording accurately: the
controller and the RAG service disagree on env-var *names*. `presets/ragengine/config.py`
reads `EMBEDDING_SOURCE_TYPE`, `LOCAL_EMBEDDING_MODEL_ID` and `REMOTE_EMBEDDING_URL`, while
the controller emitted `EMBEDDING_TYPE` and `MODEL_ID` — so the service never saw the
setting at all and fell through to its own default, `BAAI/bge-small-en-v1.5`, which is
exactly the model observed above. Verified against v0.12.0's `config.py`.

So the substitution is not limited to the remote path: **`spec.embedding.local.modelID` is
silently ignored too**, and a RAGEngine asking for a specific local embedding model quietly
gets bge-small. The PR fixes the remote injection and the `EMBEDDING_SOURCE_TYPE` rename;
its author explicitly flags the local `modelID` mismatch and the inert
`local.modelAccessSecret` as still open.

That makes the deferral more, not less, justified: the declared embedder is ignored on both
paths. Revisit when a release fixes the local path as well, not merely the remote one. v0.13.0 fixes
neither (checked 2026-11-09).

## M8b — both Standalone serving engines on one L4 (2026-09-24)

The kind lane cannot serve SGLang tokens at all (its CPU image is amd64-only) and serves vLLM's
only on CPU, so the engine choice `ModelPool.spec.serving.engine: vllm | sglang` had never been
exercised on the hardware it exists for. This lane put both engines on one NVIDIA L4 in turn.

| | Cluster | Node | Engine images |
| --- | --- | --- | --- |
| `aidp-m8-l4`, `us-central1-a`, private nodes + Cloud NAT | 1× e2-standard-2 (pd-standard) + 1× **Spot** g2-standard-4 / L4 (Hyperdisk Balanced) | GKE-managed driver | `vllm/vllm-openai:v0.30.0`, `lmsysorg/sglang:v0.5.20` |

Gate: `test/e2e/m8_serving_test.go`'s `[nightly]` real-token spec, once per engine with
`E2E_SERVING_ENGINE=vllm|sglang E2E_SERVING_ACCELERATOR=gpu-l4`, against
`Qwen/Qwen2.5-0.5B-Instruct`. Both passed: the ModelPool reports `Serving=True`, and a chat
completion for "Say hello in exactly 3 words." came back from each engine with an assistant
message and `finish_reason: stop`.

| Engine | ModelPool applied → Deployment Ready | Spec total |
| --- | --- | --- |
| vLLM (`:8000`, `/health`) | 8 min 0 s | 560 s |
| SGLang (`:30000`, `/ready`) | 13 min 21 s | 860 s |

Both times include pulling a 10 GB-class CUDA image through the NAT and downloading the model
on a fresh node; neither engine was retried. SGLang's longer start is its CUDA-graph capture
before it reports ready, the documented trade for having no first-request compilation stall.

What the lane changed in the tree, all found by running it:

- **SGLang GPU sizing** asked for 4 CPU / 16Gi, which no g2-standard-4 (about 13Gi allocatable)
  can schedule. Now 2 CPU / 10Gi, with the node shape recorded next to the constants.
- **ModelPools need a Ready ModelArtifact, and the artifact reconciler runs an Argo Workflow**
  whose output parameters go through Argo's artifact repository. The lane profile had turned
  MinIO and the workflow templates off; the bootstrap now installs Argo Workflows and points its
  repository at the chart's MinIO, as the kind bootstrap does.
- The three quota walls listed at the top (SSD, addresses, authorized networks) each cost one
  failed cluster creation before the script learned them.

Cost: the default pool and NAT ran about four hours across the retries, the L4 node about 40
minutes; roughly $2. Torn down the same night; the throwaway `aidp-lane` registry was deleted too.

## M37b — queue-depth scaling on one L4 (2026-10-24)

`ModelPool.spec.autoscaling.metric: QueueDepth` (a KEDA ScaledObject over Prometheus, instead of
the CPU HPA) had run only on the kind lane's vLLM CPU. This lane ran the same spec on a GPU: the
serving profile of `hack/serving/bootstrap-serving-gke.sh`, which now installs Prometheus and
KEDA as the kind bootstrap does (step 4c).

| | Cluster | Nodes | Engine image |
| --- | --- | --- | --- |
| `aidp-p4-l4`, `us-central1-c`, private nodes + Cloud NAT | 1× e2-standard-4 (pd-standard) + 1× **Spot** g2-standard-4 / L4 | GKE-managed driver | `vllm/vllm-openai:v0.31.0` |

Gate: `E2E_SERVING_ACCELERATOR=gpu-l4 go test -tags=e2e ./test/e2e/ -ginkgo.focus="M37b:"`, against
`Qwen/Qwen2.5-0.5B-Instruct`. **Passed, 1 of 1 in 903 seconds.** The pool served on the L4,
Prometheus scraped vLLM's queue and the ScaledObject went Ready. Six clients started at
08:39:30Z; KEDA had set the Deployment to two replicas by 08:40:01Z, its HPA reading the
target of 2 per replica. With one GPU on the project (GPUS_ALL_REGIONS is 1), the second replica
stayed Pending (`2 Insufficient nvidia.com/gpu`) while the first kept serving, which is what the
spec checks on a one-GPU lane. A reconcile of the pool left KEDA's count alone, and after the
load stopped the pool went back to one replica once the five-minute window passed.

What the lane changed in the tree:

- **The serving lane installs Prometheus and KEDA** (step 4c), pinned like the kind bootstrap's.
- **M37b takes `E2E_SERVING_ACCELERATOR`** as M8 does. On a lane with fewer than two GPUs it
  checks that the second replica waits for a GPU instead of serving. It onboards its namespace
  only on kind, because the serving lane runs no kagent and enforces no NetworkPolicy; the first
  attempt timed out waiting for a Workspace there.
- us-central1-a had no e2-standard-4 capacity on the second attempt (`GCE_STOCKOUT` at cluster
  creation); `ZONE=us-central1-c` worked, and it has L4s too.

Cost: about an hour of nodes and NAT across three bring-ups, the L4 about 30 minutes; under $2.
Each attempt tore itself down, the `aidp-lane` registry included.

## The closing lane — the whole platform on GKE (2026-09-26)

The debt-closure plan ended with one lane that ran the kind gates unchanged against real cloud
infrastructure. The project had 6 vCPUs of `CPUS_ALL_REGIONS` free, the rest held by unrelated
workloads, and the G2 node alone takes 4. So the lane ran as two clusters in turn, both in
`us-central1-a` with private nodes behind a lane NAT, each torn down the same session with the
`aidp-lane` registry deleted at the end.

- **Platform phase**: `PLATFORM=full NO_GPU=1 WITH_KAITO=1 hack/serving/bootstrap-serving-gke.sh`
  on one `e2-custom-6-24576` node with Dataplane V2, which runs `hack/kind/bootstrap.sh TARGET=gke`
  and cross-builds every image to the lane registry. **M4b, M26, M9 and M20c passed**: kagent 1.0
  on Agent Substrate, Workspace onboarding, per-session metering, and kaito-rag memory.
- **GPU phase**: `hack/serving/bootstrap-serving-gke.sh` (serving profile) plus a Spot L4. **M8's
  vLLM spec passed**: a model onboarded into MinIO on a PVC was mirrored (953 MiB) into the pool's
  cache PVC on pd-standard, and vLLM served real tokens from it. The Spot node was preempted once
  mid-run and came back on its own.

What the lane found, each fixed in the tree:

1. **Substrate runs on GKE** with the PodCertificateRequest and ClusterTrustBundle APIs enabled as
   unstable APIs at cluster creation. Nothing else was needed; this was the plan's open spike 0.6.
2. **GKE's default StorageClass is pd-balanced**, which counts against `SSD_TOTAL_GB`, already over
   its limit in the region. Both lane modes make `standard` (pd-standard) the default on the
   throwaway cluster.
3. **GKE admits `system-*-critical` priority pods only where a ResourceQuota scopes them in.**
   Volcano's admission job was refused. The GKE target gives each upstream namespace the same
   allowance `kube-system` has.
4. **GKE serves no CiliumNetworkPolicy.** The chart's API-server egress allowance for the gateway
   ext-proc and memory-mcp now renders either way (`networkPolicy.apiServerEgress.mode`): Cilium
   `toEntities` on kind, or a plain NetworkPolicy to the control plane's endpoint IPs on GKE.
5. **GKE reserves RuntimeClass `gvisor` for GKE Sandbox nodes.** The dev profile's runc stand-in
   installs under `sandboxPool.runtimeClass.dummyName`, and the operator maps `sandbox.runtime:
   gvisor` to it (`SANDBOX_RUNTIME_CLASS_NAMES`).
6. **Non-root images can't write fresh block volumes.** Both the MinIO server and the model-sync
   init container hit this, because kind's local-path volumes are world-writable and hid it. Both
   pods now set `fsGroup` 1001.
7. **KAITO's real shapes**: the engine's pods carry `kaito.sh/ragengine=<engine>`, and its
   Deployment is unlabelled and named after the engine. The provisioner's lookup and its
   NetworkPolicy had used another label, so the policy selected nothing.
8. **KAITO ranks FAISS results farthest-first on v0.12.0.** Its hybrid retriever adds FAISS's L2
   distance to a BM25 bonus and keeps the highest scores. "What does the llama eat" ranked the
   llama note last at every top-k, and truncation returned the farthest documents. kaito-rag
   therefore stores into Qdrant: `vectorDBURL` is required by admission, the chart ships one
   Qdrant that only engines may reach, and engines egress only to DNS, Qdrant and HTTPS. On
   Qdrant the same queries ranked the right note first, including a paraphrase.
9. **Smaller fixes**: memory-mcp needed an egress pinhole to engines. Index names use the
   identifier alphabet memory-mcp accepts. Deleting a cluster orphaned five PVC disks, so the
   teardown now releases PVCs first and sweeps unattached disks labelled with the cluster's name.
   The serving lane drops Argo's quick-start MinIO, whose quay.io image no longer pulls.

Cost: roughly 3.5 hours of lane time across both clusters. That is well inside the approved $2–5;
the Spot L4 ran for about 45 minutes of it.

## M5d — memory-preserving pause on GKE Pod Snapshots (2026-09-26)

`sandbox.hibernation: Snapshot` checkpoints an idle sandbox's memory and root filesystem before
suspending it, and the resumed pod is restored from the checkpoint. The only restore path that
exists today is GKE Pod Snapshots: containerd's CRI restore is being withdrawn and Kubernetes'
pod-level checkpoint/restore (KEP-5823) is not yet alpha. So the gate is this lane:

```bash
PROJECT=<project> CLUSTER=aidp-snap PLATFORM=full NO_GPU=1 WITH_POD_SNAPSHOTS=1 \
  DEFAULT_MACHINE_TYPE=e2-custom-6-24576 DEFAULT_NODES=1 IMAGE_TAG=snap \
  hack/serving/bootstrap-serving-gke.sh
E2E_IMAGE_REGISTRY=us-central1-docker.pkg.dev/<project>/aidp-lane E2E_IMAGE_TAG=snap \
  E2E_SKIP_MANAGER_BUILD=true go test -tags=e2e ./test/e2e/ -ginkgo.focus="M5d"
PROJECT=<project> CLUSTER=aidp-snap hack/serving/teardown-serving-gke.sh
```

The lane is GKE 1.35.8 on the regular channel, created with `--enable-pod-snapshots` and
Workload Identity. The platform runs on one e2-custom-6 node; a one-node GKE Sandbox pool on
n2-standard-2 carries the sandbox pods (snapshots refuse E2). The bucket has hierarchical
namespace and no soft delete, and IAM is granted on the bucket only: to the test namespace's
KSAs (`tokenSource: podKSA`) and to GKE's service agent. It needs 8 vCPUs, so CPUS_ALL_REGIONS
was raised from 12 to 16 for it.

Result: M5d 2/2. An agent that handled two turns was checkpointed 90 s after its last one (the
trigger reported `Complete`; the PodSnapshot went Checkpoint → StorageReplicated → Ready), then
suspended with no pod. The next request through the gateway woke it, and the new pod answered
with the same boot ID and a handled-count of 3: the same process, not a restart.
`SandboxMemory` read `Snapshotted`, then `Restored`. Deleting the agent deleted its
PodSnapshots, and GKE emptied the bucket (0 bytes before teardown).

What the lane found:

1. **GKE admits no one but its own controller to modify a PodSnapshot.** A ValidatingAdmissionPolicy
   (`gke-pod-snapshot-validating-admission-policy`) refused the operator's owner reference, so
   the snapshot stayed unowned and the agent's first pause stalled. Snapshots are now deleted
   explicitly on the sandbox facet's teardown (by the names the agent's triggers recorded), and
   the operator needs only get and delete on them.
2. **GKE's restore match ignores environment variables.** A restored process keeps its old
   in-memory environment (GKE writes the new one to `/proc/gvisor/spec_environ`). The model,
   tools and system message all reach the harness as env, so a sandbox recreated for a changed
   system message woke up as the old process with the old configuration. A template change
   now drops the agent's snapshots before recreating the claim. The new sandbox cold-starts on
   the new configuration and reports `ColdStarted`, which M5d's second spec now asserts.
3. **A transient registry failure resolving kagent's ADK digest stopped the bootstrap at step
   4.** `bootstrap.sh` now passes through a `KAGENT_ADK_IMAGE` the caller already knows.
4. **A floating image tag doesn't redeploy on GKE.** The pushed `:snap` tag was already cached on
   the node, so a restart kept the old operator. Redeploys to the lane pin the digest.

The real CRD schemas matched what the operator writes and reads (policy grouping and retention,
the trigger's `status.snapshotCreated.name`, the snapshot's Ready condition, `tokenSource`).
Teardown removed the cluster, disks, bucket (and with it every grant), NAT, router and the lane's
image registry. Cost: about 1.5 hours of a 6-vCPU E2 node and a 2-vCPU N2 node — well under the
approved $1–3.

## The nightly specs on GKE again: M5d and M20c on one lane (2026-09-27)

After a clean full `make e2e-fast` (126/126), the 18 specs that lane skips were run: 13 locally
(M8's two nightly engines, the five M25b coding harnesses, M4 on a throwaway kagent 0.10 kind
cluster, and the five kubebuilder scaffold specs on a throwaway plain kind cluster, since they
`make undeploy`/`uninstall` into `agentidp-system`) and five on one GKE lane:

```sh
PROJECT=<project> CLUSTER=aidp-lane2 PLATFORM=full NO_GPU=1 WITH_POD_SNAPSHOTS=1 WITH_KAITO=1 \
  DEFAULT_MACHINE_TYPE=e2-custom-6-24576 DEFAULT_NODES=1 IMAGE_TAG=lane2 \
  hack/serving/bootstrap-serving-gke.sh
```

M5d passed as before (2/2). M20c's first spec timed out: the RAG service pod (500m CPU) sat
Pending on a default node whose requests were already at 94%. The platform had grown since the
closing lane (Milvus, Presidio, Substrate's Postgres), so it and KAITO no longer share one 6-vCPU
node. With a 2-vCPU node added, M20c passed 3/3. The lane script now adds that `kaito` pool itself
whenever `WITH_KAITO=1` runs on the full platform, taking the lane to 10 vCPUs of
`CPUS_ALL_REGIONS`. Teardown removed the cluster, its three pools, disks, bucket, NAT, router and
the `aidp-lane` registry. Cost: about an hour of the three nodes, within the approved $2–4.

## The provider-hub gaps lane — GPU, gVisor, microVMs and Substrate on GKE (2026-11-12)

Three throwaway lanes in `us-central1-a`, each torn down the same day with the `aidp-lane` registry:
**A**, the full platform (`PLATFORM=full NO_GPU=1 WITH_KVM=1`) plus a GKE Sandbox pool
(`WITH_GVISOR=1`); **B**, the serving profile on one Spot L4 (`GPU_MODE=whole|timeslice|mps|dra`,
`GPU_MACHINE_TYPE=g2-standard-8` for the sharing modes); **C**, OpenShift (OKD) on a VM, below.

Passed:

- **A:** M53 5/5, including a Declarative agent in a Substrate microVM (Kata on Cloud Hypervisor)
  on a nested-virtualization node, answering through the gateway; M54 4/4 (sandboxes as Substrate
  actors, through the relay Deployment); M44 12/12 on GKE Sandbox (real gVisor).
- **B:** M56 in every mode: the GPU model is matched (a `gpu-l4` pool serves on the L4, a
  `gpu-h100` pool stays Pending saying why), two pools share one L4 under time-sharing and under
  MPS, and with `gpuAllocation: dra` a pool claims the L4 from NVIDIA's DRA driver by product name.
  M55 trains on the L4 (`nvidia-smi` shows the OpenRL server's process).

What the lanes found, each fixed in the tree:

1. **atelet pulls actor images itself, anonymously.** A Substrate actor's image in a private Artifact
   Registry failed its golden snapshot (`DENIED: Unauthenticated request`). On GKE,
   `install-kagent-v1.sh` now points atelet at the node's kubelet credential provider.
2. **A sandbox's idle deadline expired while it was in use.** The server moved it at most once a
   minute; with `idleTTLSeconds` 60 a busy sandbox expired between moves. It now moves at least
   every quarter of the TTL.
3. **The Code Mode relay could not resolve NATS on GKE.** GKE's resolv.conf (`ndots:5`, six search
   domains, two answered by the metadata server) made the relay's lookup outlast its 10-second dial.
   The relay now dials an absolute name (trailing dot).
4. **The OpenRL GPU image saw no driver, then no compiler.** GKE mounts the driver under
   `/usr/local/nvidia`, which `LD_LIBRARY_PATH` must name; Triton compiles kernels at run time and
   needs `gcc`. The CPU fallback had hidden both: the build passed on CPU while holding the GPU.
5. **Substrate's microvm class ships no SandboxConfig through `kagent install`.**
   `hack/kind/install-substrate-microvm.sh` stages Kata's kernel and image, virtiofsd and Cloud
   Hypervisor into Substrate's object store from a Job (checked against the template's digests) and
   applies the `microvm` SandboxConfig.
6. **Smaller fixes:** M53's agent-sandbox class copies the cluster's `gvisor` RuntimeClass (handler
   and scheduling) instead of naming `runsc`; release manifests download with retries
   (`manifest()`), since a cut download stopped bootstraps; the DRA driver takes ~20 minutes to
   publish its ResourceSlice on a fresh node; two lanes at once need distinct `MASTER_CIDR`, and one
   region holds one all-subnets Cloud NAT, which the lanes share.

### Lane C: OpenShift and Open Data Hub on a VM (2026-11-12 and 13)

OKD 4.22 through OpenShift Local (`crc`, OKD preset, so no pull secret) on an `n2` VM with nested
virtualization, reached over IAP. agent-sandbox v1.0.6 and the chart (images from the lane
registry through the cluster's global pull secret), then Open Data Hub 3.6 from its catalog image.

Passed: the operator, MinIO and Dex ran under `restricted-v2` with user IDs from their namespace's
range; the operator logged that it detected OpenShift; the API answered through its passthrough
Route; a TrueForge `SandboxService` ran `id` in a sandbox as the sandbox namespace's user and
wrote to `/workspace`; a `DataScienceCluster` (Kueue, Ray, pipelines and dashboard `Removed`)
became Ready beside it; `PlatformInventory` reported `open-data-hub` served and ready at v3.6.0.

Found, and fixed or documented ([openshift.md](../guides/openshift.md)):

1. **The API-server egress policy defaulted to a CiliumNetworkPolicy**, which OVN-Kubernetes does
   not serve, so a `SandboxService` never reconciled. OpenShift needs `apiServerEgress` mode `cidr`
   with the API's endpoints on port 6443; the operator now logs an error at start when the mode is
   `cilium` and Cilium's policy is not served.
2. **Dex with neither connectors nor dev users crash-loops**, which held `helm --wait` to its
   deadline. The chart now refuses to render it.
3. **A `DataScienceCluster` needs a `DSCInitialization` first** on Open Data Hub 3.6; OLM does not
   create one.
4. **Lane traps:** `crc daemon` stops with the SSH session that started it unless the user lingers
   (`loginctl enable-linger`); a Spot VM restarted overnight and OKD needed `crc stop` then
   `crc start`; the registry token in the global pull secret is an hour-long access token, refreshed
   before each run.

### Lane D: what lane C left unchecked on OpenShift (2026-11-13)

Two VMs in `us-central1-a`, deleted the same day with the `aidp-lane` registry, the lane NAT, a
private DNS zone and the boot image: **OpenShift Local** (OKD preset) as in lane C, and a
**single-node OKD 4.22** installed with `openshift-install` (bootstrap-in-place, platform
`none`) from the SCOS live ISO turned into a GCE image, on an `n2` with nested virtualization,
so its node has `/dev/kvm` for Kata and Substrate's microVMs.

Passed ([openshift.md](../guides/openshift.md) has the settings):

- **Webhooks:** cert-manager v1.21.2 under `restricted-v2`; the chart's certificates issued; the
  ManagedAgent webhook refused an unknown `sandbox.className` and defaulted the guardrail policy.
- **Kata:** kata-deploy 4.3.1; a `SandboxService` with `runtime: kata` ran its sandbox under
  `kata-qemu-runtime-rs` (guest kernel 6.18, host 6.12) through the new runtime map.
- **Open Data Hub's Kueue `Unmanaged`** with Red Hat's Kueue operator 1.5.1 (its public Konflux
  bundle, `registry.redhat.io` digests mirrored to the same-digest quay builds): the platform's
  queues on that Kueue, a tenant's queue admitting a pipeline pod, the `DataScienceCluster` Ready.
- **kagent 1.0 and Substrate 1.0:** installed by `kagent install` once the cluster served
  PodCertificateRequests (`CustomNoUpgrade`) and the SCCs were granted; a `SandboxService` on
  `substrate-gvisor` ran a command in an actor.

Found, and fixed in the tree:

1. **DNS through every NetworkPolicy the platform writes was broken on OpenShift.** The rules
   admitted `kube-system` on 53; OpenShift's DNS pods are in `openshift-dns` on 5353. A sandbox
   server could not resolve Substrate's API. One shared rule (`netpolicy.DNSEgress`) now admits
   both, in the operator's seven policy builders and the chart's two.
2. **`runtime: kata` named a RuntimeClass `kata` with no way to change it** for a SandboxService.
   `operator.env.runtimeClassNames` now maps a runtime to the cluster's RuntimeClass for agents
   and SandboxServices alike.
3. **Substrate's workers in every agent namespace need an SCC** (root, `spc_t`, added
   capabilities, a host path). The chart renders `agent-substrate` and the operator binds each
   Workspace namespace's `ateworker` to it.
4. **The inventory reported Red Hat's Kueue as not ready**: it looked only in `kueue-system`.
5. **Red Hat's Kueue skips unlabelled namespaces**, so queued pipeline pods ran outside every
   quota. The chart labels the pipelines namespace `kueue.openshift.io/managed`.

Not fixed, documented: gVisor does not run under CRI-O 1.35; Substrate needs `CustomNoUpgrade`, a
CRI-O sysctl for low ports and SCC grants at its install; kata-deploy's installer and Go shim
fail under SELinux and CRI-O 1.35 on OKD.

Lane traps: a CRI-O handler whose binary does not follow containerd's shim naming
(`containerd-shim-<name>-v2`) is dropped silently, and restoring containers created under another
`runtime_type` crashed CRI-O; pods created as cluster-admin get `anyuid`, so a controller's later
update (Kueue lifting its scheduling gate) is refused; a `pkill -f` pattern matches its own SSH
command.

## M67 — a NIM on one L4 (2026-11-28)

The serving profile with the NIM Operator (`WITH_NIM=1`, NIM Operator 3.1.3) on one Spot
g2-standard-4 L4, plus LiteLLM switched on (`litellm.enabled=true`, a second e2-standard-2) so the
router check runs. The owner created the three NGC Secrets in the lane cluster; no key passed
through the session.

Passed: M67 1/1 in 36 minutes. `nvcr.io/nim/meta/llama-3.1-8b-instruct:1.15.5` onboarded with its
manifest digest verified on nvcr.io; the pool ran that digest on the L4 (NIM profile
`vllm-fp8-tp1-pp1`), went Serving under `meta/llama-3.1-8b-instruct`, and answered a chat
completion from its Service and through the router by the pool's router name.

What the lane changed in the tree, all found by running it:

- **NGC entitles NIM pulls per model.** A valid key got a token for
  `nim/meta/llama-3.2-1b-instruct` with no pull rights (`access []`), while
  `llama-3.1-8b-instruct` pulled; onboarding said "a private image needs credentials" although
  they were sent. It now names the missing entitlement, and the pin moved to the 8B.
- **The NIM Operator leaves a cache claim's access mode empty** unless the NIMService sets
  `volumeAccessMode`, and the API server rejects the claim. The operator now always sets it
  (ReadWriteOnce, or the pool's `storage.cache.accessMode`).
- **An 8B's full 131072-token context needs 16 GiB of KV cache**, more than the 10.6 GiB the L4
  has after the weights, and the engine refuses to start. `ServingClass.spec.nim.env` now carries
  NIM's settings to every NIM of the class; M67 sets `NIM_MAX_MODEL_LEN=8192`.
- `kubectl` commands typed one by one through the desktop app's message box run in separate
  shells, so a key read with `read -rs` in one never reached the next: the Secrets are created
  in one command line typed into the terminal itself (docs/guides/serving-classes.md).

Cost: about 1.5 hours of the lane (three nodes and the NAT), roughly $1. Torn down the same day
with the `aidp-lane` registry.

## M66b — KAI shares one L4 between two pools; e2e-fast on a GCE kind lab (2026-11-28)

**e2e-fast, on a GCE VM** (n2-standard-16, 1 TB pd-standard, `hack/lanes/gce-kvm.sh`, the operator
rebuilt at the KAI commit): 224 of 226 in 160 minutes. The two failures were M60's Harbor jobs in
ImagePullBackOff: nothing built `harbor-runner` for kind (the earlier Mac lab had a hand-built
copy). The bootstrap now builds it; with it loaded, M60 passed 6/6, and M60b, run after the load,
passed in the lane. Bringing the lab up also found Presidio's analyzer hanging at start (its
gunicorn worker deadlocked after fork, listening but never answering), which held `helm --wait`
past its timeout; it now has a liveness probe.

**M66b, on the GKE serving lane** with `GPU_MODE=kai` (one Spot g2-standard-8 L4, two
e2-standard-2): 2/2. Two vLLM pools with `hardware.fractional: kai, gpuFraction: "0.5"` ran on the
one GPU, neither requesting `nvidia.com/gpu`, KAI holding the GPU with its `gpu-reservation` pod,
and each answered a chat completion; a third asking for 0.6 stayed Pending, its pool
`Unschedulable`.

What the lane changed in the tree, all found by running it:

- **KAI v0.19 hands a share its GPU through `NVIDIA_VISIBLE_DEVICES`**, read from a ConfigMap it
  writes, even with the GPU Operator on CDI. With no runtime class the pod saw no GPU and vLLM
  stopped with "Failed to infer device type"; on the Operator's `nvidia` RuntimeClass (KAI's own
  default for `admission.gpuFractionRuntimeClassName`) both engines found CUDA.
- **One e2-standard-2 cannot carry the GPU Operator and KAI** beside the platform: KEDA stayed
  Pending at 96% CPU requested. `GPU_MODE=kai` and `WITH_NIM=1` now default to two.

Cost: the VM about 4.5 hours (roughly $4) and the GKE lane about an hour (roughly $1). Both torn
down the same day, the `aidp-lane` registry and the lane NATs with them.


## Six limits lifted: openrl on kueue-job, MultiKueue on Karmada, KAI memory caps, NIM on a share, KubeVirt on arm64 kind, Kata QEMU in kind (2026-11-28/29)

**On this Mac's kind lane** (arm64, no KVM): M64 by emulation, the KubeVirt sandbox class booting
Ubuntu guests through the provider's hook sidecar (host-passthrough CPU rewritten to `max`). The
conformance suite passed every required check
(`docs/conformance/sandbox/kubevirt-ubuntu-arm64-emulated.yaml`; per-sandbox images are refused in
v1, so that optional profile skips). A guest takes about two minutes to answer.

**Lane A, a GCE KVM VM** (`agentidp-lane-gce`, n2-custom-14-65536, `hack/lanes/gce-kvm.sh`):

- `hack/lanes/gce-kvm.sh kata`, then M58 2/2 on `kata-qemu-runtime-rs`, and its conformance report
  14/14 (`docs/conformance/sandbox/kata-qemu-runtime-rs.yaml`);
- M55 3/3, the openrl build as one Job pod on a `kueue-job` class among them;
- M23j 3/3 on the OCM fleet (`make fleet-up-multikueue`), then 3/3 on the Karmada fleet
  (`make fleet-up-multikueue-karmada`), an openrl build dispatched to a spoke on each;
- e2e-fast 227/228 in 140 minutes. The one failure, M16's quiet-window spec, waited for no
  namespace to be Terminating while the hub still held the deleted spokes' namespaces (below);
  with them gone, M16 passed 5/5.

**Lane B, GKE** (`aidp-kai-hami`, `GPU_MODE=kai WITH_NIM=1`, KAI at `gpuSharingMode: HamiCore` with
HAMi's isolator, one Spot g2-standard-8 L4):

- M66b 2/2: two vLLM pools on halves of the L4, each answering. HAMi-core held each one to 11517
  of the GPU's 23034 MiB (`CUDA_DEVICE_MEMORY_LIMIT`, `libvgpu.so` preloaded), and a third pool
  asking for more than was left stayed Pending, saying why;
- M67 2/2: the Llama 3.1 8B NIM on the whole GPU, answering from its Service (this lane runs no
  router; that leg passed on 2026-11-28), then the same NIM on a 0.85 share, HAMi-capped, beside a
  Qwen 0.5B vLLM pool on the remaining 0.15, both answering.

What the runs changed in the tree, all found by running them:

- **One NAT per region's network.** The GKE bootstrap refused to create its NAT beside the GCE
  lane's (`agentidp-lane-nat` serves every subnet); it now reuses the region's existing NAT and
  leaves it to its owner, and `gce-kvm.sh down` keeps that NAT while a GKE cluster is in the
  region.
- **HAMi's isolator on COS** needs `paths.containerVgpuMount=/home/kubernetes/bin/nvidia/vgpu`:
  `/usr/local` is read-only there.
- **g2-standard-8 for the sharing modes:** two serving pods at 2 CPU and 8 GiB each do not fit a
  g2-standard-4.
- **The kagent digest lookup** read `imagetools` output with an `awk` that exited at the first
  match; under `pipefail` the SIGPIPE failed the install. It reads to the end now.
- **Kueue's webhook on a fresh spoke** answers its Service before it admits: `setup-multikueue.sh`
  now waits on a server-side dry-run apply, not the endpoint.
- **karmadactl's container ran as root** and left root-owned Karmada state in the user's home on
  Linux; it runs as the caller.
- **A worker is an OCM cluster only while its ManagedCluster lives:** the tenant controller took
  any `agentidp-spoke-*` namespace for one, and a terminating namespace blocked M23j on Karmada.
- **M58 waits for its namespace** to finish terminating between runs, and `install-kata.sh` waits
  for kata-deploy's label on workers only (its Jobs do not tolerate the control plane).
- **`make fleet-down` left the hub's spoke namespaces Terminating for good:** a deleted spoke's
  work agent never drops OCM's cleanup finalizer from its ManifestWorks and work RoleBinding. It now
  drops it from what is already being deleted.
- **vLLM on a small capped share** (0.15 of the L4, 3.4 GiB) crash-looped twice. First, the fixed
  2 GiB KV budget, set for CPU pools, overflowed it beside the weights. Then, at vLLM's default
  batch of 256, the sampler's warm-up overran the 10% of memory vLLM leaves free (256 x Qwen's
  152k vocabulary is 150 MiB a copy). On a memory-capped KAI share the builder now drops the KV
  budget and sets `--max-num-seqs` to the share's fraction of 256 (38 at 0.15).
- **The specs' checks:** HAMi-core writes its own lines to a capped pod's stdout, and kubectl adds
  "Defaulted container" for a multi-container pod, so M66b and M67 read the memory figure and the
  cap from matching lines. M67 also deletes a curl probe pod that an interrupted run left behind,
  since applying the same spec keeps the old, finished pod.

Cost: lane A about 8.6 hours (roughly $7), lane B about 11 hours, the L4 node 2.5 of them (roughly $4). Both torn down, with the `aidp-lane`
registry and the lane NAT.

## The pin bump's gates: NIM Operator 3.1.4 on one L4, and a GCE kind lab (2026-12-01)

**M67 on NIM Operator 3.1.4** (the serving profile with `WITH_NIM=1`, one Spot g2-standard-4 L4,
LiteLLM on): 1/1 in 16 minutes. The owner created the NGC Secrets in the lane cluster, as in the
guide. The 8B NIM onboarded with its manifest verified on nvcr.io, served on the L4, and answered
from its Service and through the router. 3.1.4's NIMService schema matches the vendored CRD
field for field, so nothing in the tree changed.

**On a GCE kind lab** (`hack/lanes/gce-kvm.sh`):

- e2e-fast passed 209 of 213. The four LangGraph failures came from a harness image rebuilt onto
  openai 3.x, which runs on httpx2; they pass after `openai.Timeout`.
- Fleet lanes: OCM 29/29 and mixed 33/33. Karmada passed 27 of 28; M23d passes after the Karmada
  Pull deadlock was worked around ([fleet.md](../guides/fleet.md),
  [karmada-io/karmada#8137](../ecosystem/karmada-pull-member-delete-deadlock.md)).
- KubeVirt v1.10.0: M64 1/1.

Cost: the lab about 9 hours (roughly $8). The GKE lane about 1.5 hours (roughly $1), most of it
waiting for the Secrets. Both torn down the same day.

## Kueue v0.21.0, Karmada v1.19.2 and gVisor 20261123.2 on a GCE kind lab (2026-12-02)

Kueue 0.21.0 ran 1/1 with no restarts at every checkpoint. No old `clusterprofiles` CRD was on the
hub, so its Beta `MultiKueueClusterProfile` gate had nothing to trip on. The nodes ran
`runsc release-20261123.2`.

- e2e-fast passed 232 of 233. M60b's Bridge spec started Harbor before its SandboxService served,
  and the trial failed with `ConnectError`. Both M60b specs now wait for the SandboxService to be
  Ready, as M44 and M54 do, and pass 2/2.
- The Karmada lane (v1.19.2) passed 26 of 27. M23 asked a Karmada-only hub for ManifestWorks; it
  had passed before only because an OCM lane had left their CRD behind. The check now runs on the
  OCM lane only. M23j's AfterAll no longer fails after its BeforeAll skipped. On a fresh Karmada
  lane, M23 and M23j pass 5/5.
- MultiKueue: 3/3 on OCM and 3/3 on Karmada. The Karmada run re-registered all three members over
  the Clusters Karmada had kept, which ran lib-karmada's stale-Cluster removal live for the first
  time (3 of 3, and 3 of 3 again on the rerun).

Cost: the lab about 17 hours (roughly $14), 11 of them idle while gcloud waited for the owner to
sign in again. Torn down the same day.
