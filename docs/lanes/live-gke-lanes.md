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

## M20 — KAITO, and why `kaito-rag` stays deferred

`MemoryClass.spec.provider` accepts `kaito-rag`, registered as a `DeferredProvisioner`. The lane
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

**Conclusion: `kaito-rag` stays a `DeferredProvisioner`.** A governed memory provider cannot be
built on finding 3. Agent-IDP's whole claim about memory is that a MemoryBinding says exactly
what an agent's memory is and where it lives; a backend that accepts a declared embedder,
quietly substitutes another, and reports Ready would make that claim false in a way no condition
on our side could detect. Findings 1 and 2 bound what a future implementation could look like:
the no-`compute`, local-CPU-embedding shape is the only portable one, so a real provider would
manage RAGEngines in that shape only, and would need upstream to either inject the remote
embedding configuration or reject the remote shape outright.

Finding 3 is filed upstream as
[kaito-project/kaito#2365](https://github.com/kaito-project/kaito/issues/2365), with the
reproduction above, and a contributor opened
[#2366](https://github.com/kaito-project/kaito/pull/2366) against it the next day.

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
paths. Revisit when the local path is fixed as well, not merely when #2366 merges.
