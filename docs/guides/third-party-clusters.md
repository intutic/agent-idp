# Placing agents on clusters a third party runs

A fleet can include member clusters the platform does not operate: a partner's region, a
customer's own cluster, a sovereign cloud. A `FleetCluster` with `spec.operator: ThirdParty`
records one. This guide covers what such a cluster can see and do, and the controls the platform
puts around it.

## The threat model

A third-party cluster runs the agent, so it has the agent.

**What it sees.** Every manifest placed on it:
- the agent's system prompt and configuration;
- its tool bindings;
- its model routing: which model it calls, and through which gateway.

Secrets are never propagated, so it sees no model key or tool credential the hub holds. The spoke
supplies its own, through its own Secrets or External Secrets.

**What it can forge.**
- Everything it reports: the agent's status, phase and conditions, through its PlacedAgentReport
  on OCM or the ResourceBinding status on Karmada.
- What it says about itself: its ClusterClaims on OCM, its registered region on Karmada.

**What it can withhold.** Execution. It can stop running the agent, or report that it runs when
it does not.

**What residency means there.** The FleetCluster's `jurisdiction` is the fleet admin's assertion,
and placement enforces it exactly. That the cluster really stays in that jurisdiction rests on
the operator's contract, not on anything the platform can measure. The platform makes no
technical claim beyond that.

## The controls

- **Opt-in per tenant.** A third-party cluster takes no agent unless its Tenant sets
  `spec.placement.allowThirdPartyClusters: true`. Without it the agent's `Placed` condition says
  how many clusters were "run by a third party, which the tenant does not allow".
- **The record is the hub's.** Jurisdiction, region, tenant reservation and operator come from
  the FleetCluster, which only `agentidp-fleet-admin` can write. A cluster cannot move itself into a jurisdiction
  or out of a reservation. Where its own claims disagree, its record goes `Consistent=False` with a
  `SpokeDisagrees` event and takes no new agents.
- **Reports are bounded and never trusted.** The hub keeps at most 32 conditions and 16 KiB per
  cluster, cuts messages to 1024 characters, and ignores a report filed under another agent's
  name. A cluster that stops reporting has its conditions shown `Unknown` (`ReportStale`).
  Placement and admission never read a report.
- **The agent says who runs it.** `status.placement.clusters[].operator` is `ThirdParty` for such a
  cluster, beside that cluster's reported conditions, so a reader knows whose word they are reading.
- **Identity is pinned.** OCM: the cluster's credentials are its klusterlet's, issued when the hub
  accepted it. Karmada: only Pull-mode members are accepted, and a re-registered member is frozen
  until the fleet admin records its new uid.

## Revoking a cluster

- **Stop new placements:** `kubectl patch fleetcluster <name> --type merge -p '{"spec":{"cordoned":true}}'`.
  Agents already there stay.
- **Take everything off it:** delete its FleetCluster. Each agent placed there is withdrawn on its
  next reconcile, within 30 seconds, and placed elsewhere if another cluster is eligible. On OCM,
  the FleetCluster's finalizer also removes the status reporter add-on, and with it the cluster's
  hub credential.
- **Cut its access to the hub entirely:**
  - OCM: `clusteradm` can unjoin it, or set `hubAcceptsClient: false` on its ManagedCluster.
  - Karmada: delete its Cluster. The member's agent loses the access `karmadactl register` granted
    it, and cannot work again until it is registered anew.

## Metering

A placed agent's model calls go through the member cluster's own model gateway, not the hub's
LiteLLM, so the hub meters nothing of them itself. A member that runs the metering pipeline
reports what it metered instead, by hour and meter (see [fleet.md](fleet.md#usage)). That is the
cluster's word, which the hub cannot check. It bounds each hour (a known meter, a finite value
within a per-meter cap, an hour within the last 25) and keeps it apart from what it metered
itself. Billing exports a third-party cluster's reports only when the TelemetryPolicy says so:
`billing.memberReported.thirdParty: Include` (the default is `Exclude`).

## Not covered

- **Attestation.** Nothing proves where a cluster runs or what code it runs. A confidential-
  computing attestation would be the place to start.
