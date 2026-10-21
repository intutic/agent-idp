# Fleet v2: from OCM Placements to hub-decided placement

**Status:** applies from the release that adds `FleetCluster` (Fleet v2 F1 and F2). The old fields
keep working, with an admission warning, until the next API version.

## What changed

Before Fleet v2 the hub turned `ManagedAgent.spec.placement` into an OCM Placement that selected
clusters by their own ClusterClaims (`jurisdiction.agentidp.io`, `region.agentidp.io`,
`tenant.agentidp.io`). A ClusterClaim is written on the spoke, and an accepted spoke can rewrite
its own ManagedCluster labels too. Residency and tenant reservation were therefore only as
trustworthy as each spoke.

Now the hub keeps its own record of every member cluster, a cluster-scoped
[`FleetCluster`](../../api/v1beta1/fleetcluster_types.go) that only fleet admins write. It holds
the cluster's jurisdiction, region, tenant reservation and operator. The operator's scheduler
picks clusters from these records, and OCM only delivers (one ManifestWork per chosen cluster).
A spoke's claims are compared with its record (`Consistent`) and never obeyed. The OCM Placement
an agent or tenant had is deleted on its next reconcile.

## Steps for a fleet admin

1. **Record every member cluster.** One FleetCluster per ManagedCluster. The fleet bootstraps
   (`hack/fleet/bootstrap-fleet*.sh`) do this for their spokes.

   ```yaml
   apiVersion: platform.agentidp.io/v1beta1
   kind: FleetCluster
   metadata: {name: spoke-eu}
   spec:
     backend: {ocm: {managedCluster: spoke-eu}}
     jurisdiction: EU
     region: eu-west
     operator: Platform        # or ThirdParty
     # tenant: acme            # reserves the cluster for one cluster-isolated tenant
     labels: {tier: gold}      # anything a placement may select on
   ```

   `kubectl get fleetclusters` shows Ready and Consistent. A cluster with no record is never
   chosen.
2. **Grant writes deliberately.** `fleetcluster-editor-role` and `-admin-role` exist like every
   kind's. Bind them cluster-wide only to fleet admins. A namespace RoleBinding cannot reach a
   cluster-scoped kind.
3. **Reserve clusters by record, not by ClusterSet.** For a tenant with `isolationMode: cluster`,
   set `spec.tenant` on its FleetClusters. `Tenant.spec.placement.clusterSet` is no longer needed
   (it is deprecated). `Tenant.status.reservedClusters` lists the Ready ones.
4. **Third-party clusters.** Set `operator: ThirdParty`. A tenant's agents land there only with
   `Tenant.spec.placement.allowThirdPartyClusters: true`.

## Steps for agent authors

Replace the deprecated fields with `clusterSelector`. It matches a FleetCluster's `spec.labels`
plus derived labels:

| Before | After (`spec.placement.clusterSelector`) |
|---|---|
| `clusterSet: agentidp-fleet` | `matchLabels: {fleet.agentidp.io/cluster-set: agentidp-fleet}` |
| `requiredClaims: [{name: region.agentidp.io, values: [eu-west]}]` | `matchExpressions: [{key: fleet.agentidp.io/region, operator: In, values: [eu-west]}]` |
| `requiredClaims: [{name: jurisdiction.agentidp.io, values: [EU]}]` | `matchLabels: {fleet.agentidp.io/jurisdiction: EU}`, though residency already requires it |
| `requiredClaims: [{name: tier, values: [gold]}]` | `matchLabels: {tier: gold}` (a FleetCluster label now, not a ClusterClaim) |

`fleet.agentidp.io/operator` (Platform, ThirdParty) and `fleet.agentidp.io/backend` (ocm) are
selectable too. A placement with no selector takes any eligible cluster. A placement may not mix
`clusterSelector` with the old fields.

The old fields keep their meaning through the mapping above, with one difference: they now read
FleetCluster records, not the spoke's ClusterClaims. A claim name other than jurisdiction or
region needs a matching FleetCluster label, or nothing matches.

## What the scheduler does

A cluster is eligible when its FleetCluster is Ready and all of the following hold:
- it is reserved for exactly the agent's tenant when that tenant is cluster-isolated, and
  reserved for nobody otherwise;
- it is in the jurisdiction the agent's residency requires;
- it is not run by a third party, unless the tenant allows that;
- it matches the selector.

Clusters already running the agent keep it while they stay eligible. A cordoned cluster, or one
whose own claims contradict its record, takes no new agents. The remaining clusters are filled in
an order seeded by the agent's UID, so agents spread across the fleet. When fewer clusters are
eligible than asked for, the `Placed` condition says how many, and why the others were excluded.
