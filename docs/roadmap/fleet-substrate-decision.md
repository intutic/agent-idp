# Fleet substrate: OCM and Karmada, with placement decided by the hub

Written 2026-10-21 and revised 2026-10-22, when Fleet v2 (F0–F6) replaced the first decision. The
AOS Buildout Plan (Part II, Phase 3) narrowed fleet sync to Open Cluster Management (OCM) or
Karmada and said to decide by spike. M23 (2026-09-22) built on OCM. The first version of this
record kept OCM alone and named three triggers to revisit that choice. All three then fired:
- an adopter runs Karmada;
- the hub needs each cluster's full status;
- some spokes are run by third parties.

## Decision

Support both, behind one placement model the hub owns:

- **The hub decides placement.** A cluster-scoped `FleetCluster` that only fleet admins write
  (`agentidp-fleet-admin`) records each member: its backend, jurisdiction, region, tenant
  reservation and operator. The operator's scheduler (`internal/controller/fleet_scheduler.go`)
  chooses clusters from these records alone. Nothing a cluster says about itself is an input.
- **Backends only deliver.** OCM delivers by ManifestWork. Karmada delivers by resource template
  and PropagationPolicy, naming exact clusters. Both sit behind one interface,
  `fleetBackend` in `internal/controller/fleet_backends.go`, so one agent can span both (M23e).
- **The API is backend-neutral.** `spec.placement.clusterSelector` matches FleetCluster labels.
  `clusterSet` and `requiredClaims` are deprecated and mapped onto it; see
  [the migration guide](../migration/fleet-v2-placement.md).

Pins: `OCM_VERSION=v1.4.0` and `KARMADA_VERSION=v1.19.0` in `hack/versions.env`.

## Why not one or the other

- **OCM alone** fails the adopter who already runs Karmada, and its spoke-asserted ClusterClaims
  were the platform's only source of jurisdiction. A spoke run by a third party could move itself
  into a jurisdiction.
- **Karmada alone** would rewrite M23–M23b and replace a pull-only model with one where Push mode
  exists and has to be refused. Its graduation (CNCF, 2026-09-03) matters for adoption, not for
  anything the platform enforces.
- **Each backend's own scheduler** would give two placement semantics, both fed by what members
  assert. Hub-decided placement gives one semantics, fed by the hub's records.

## How each criterion is met now

| Criterion (from the plan) | How |
|---|---|
| No spoke credentials on the hub | OCM's klusterlet pulls its work. Karmada members must be Pull mode: a Push-mode Cluster is refused (`PushModeRefused`). Members register with `karmadactl register` (least privilege since v1.12, after CVE-2024-56513) and run their agent with `--report-secrets=None`. |
| Jurisdiction | Recorded by the fleet admin on the FleetCluster. A spoke's own claims are only compared with it (`Consistent=False`, `SpokeDisagrees`), and are never obeyed. |
| Identity | OCM: the klusterlet's credential, issued on acceptance. Karmada: the Cluster's uid, pinned in the record. A re-registered member is frozen (`IdentityChanged`) until a fleet admin records its new uid. |
| Full status on the hub | OCM: a spoke reporter, run as the `agentidp-fleet-reporter` add-on, writes a `PlacedAgentReport` with `CurrentCluster` permission. Karmada: the ResourceBinding's aggregated status. Either way the reports are bounded, and they are never trusted for placement. |
| The operator's own access | OCM: the hub's own API. Karmada: the `agentidp-operator` ServiceAccount on karmada-apiserver (`config/karmada/operator-rbac.yaml`). It cannot register or delete clusters, write Works, read Secrets or change RBAC. |
| Third-party clusters | `operator: ThirdParty` on the record. A tenant opts in. The threat model is in [third-party clusters](../guides/third-party-clusters.md). |

## What it costs

- **Two delivery paths to keep working.** Each fleet spec (M23–M23f) runs unchanged on the OCM
  lane and on the Karmada lane, and M23e runs on the mixed lane. All three are local and heavy, so
  CI runs only the unit and envtest coverage (the scheduler, both backends against fake clients).
- **Karmada keeps what a deleted policy propagated.** So withdrawal deletes templates: the agent's
  own, the Tenant with a tenant's last agent, and the namespace with a namespace's last agent.
- **More for fleet admins to do.** Every member needs a FleetCluster record. A cluster with no
  record is never chosen.
- **Not covered on third-party clusters: proof of residency, and metering.** Residency there rests
  on the operator's contract. Metering is a row in [deferred.md](deferred.md). The third-party
  guide covers both.

## Revisit if

- A third backend is asked for (Clusternet, KubeFleet): add a `fleetBackend` and its lane, with no
  API change.
- Karmada's or OCM's pull agent changes its permission model: re-check the identity checks in the
  lanes.
- The FleetCluster record needs to be proven, not asserted, such as attested location: that is
  the confidential-computing work the third-party guide names.

Sources:
[Karmada on CNCF](https://www.cncf.io/projects/karmada/) ·
[OCM on CNCF](https://www.cncf.io/projects/open-cluster-management/) ·
[CVE-2024-56513](https://nvd.nist.gov/vuln/detail/CVE-2024-56513) ·
[Karmada security self-assessment](https://tag-security.cncf.io/community/assessments/projects/karmada/self-assessment/) ·
releases: `gh release list -R karmada-io/karmada`, `-R open-cluster-management-io/ocm`.
