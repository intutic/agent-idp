# Live GKE lanes — what real clusters proved that kind could not

Two lanes were run against real Google Kubernetes Engine clusters on 2026-09-20, in project
`inner-precept-505420-f1`. Both were torn down the same session; every cluster was created for
the lane and deleted immediately after. Costs landed around $2, well under the $10–15 (M20) and
$10–20 (M23) ceilings — the M20 lane turned out to need no GPU at all (see below).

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

Each was a single-node `e2-standard-2` cluster — 6 vCPUs total, which is all the free quota this
project has (`CPUS_ALL_REGIONS` is 12, and `intutic-staging` plus a GPU VM hold the rest). The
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

The upstream gap in finding 3 is worth reporting to kaito-project; that report is not filed —
see [docs/rfcs/](../rfcs/) for how the other upstream drafts are handled.
