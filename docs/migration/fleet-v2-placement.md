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
2. **Grant writes deliberately.** Writing FleetClusters takes `agentidp-fleet-admin`; it is not
   part of `agentidp-editor` or `agentidp-admin`. Anyone who wrote FleetClusters through those
   roles needs `agentidp-fleet-admin` bound cluster-wide. A namespace RoleBinding cannot reach a
   cluster-scoped kind. No user role writes PlacedAgentReports: only each cluster's reporter does.
   A FleetCluster reserved for a tenant is refused at admission unless that Tenant exists.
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

`fleet.agentidp.io/operator` (Platform, ThirdParty) and `fleet.agentidp.io/backend` (ocm, karmada) are
selectable too. A placement with no selector takes any eligible cluster. A placement may not mix
`clusterSelector` with the old fields.

The old fields keep their meaning through the mapping above, with one difference: they now read
FleetCluster records, not the spoke's ClusterClaims. A claim name other than jurisdiction or
region needs a matching FleetCluster label, or nothing matches.

## What the scheduler does

A cluster is eligible when its FleetCluster is Ready and all of the following hold:
- it is reserved for exactly the agent's tenant when that tenant is cluster-isolated, and
  reserved for nobody otherwise;
- it is in the jurisdiction the agent's residency requires, and not one its ProviderPolicy's
  `deniedJurisdictions` lists;
- it is not run by a third party, unless the tenant allows that;
- it matches the selector.

Clusters already running the agent keep it while they stay eligible. A cordoned cluster, one
whose own claims contradict its record, and one whose operator is older than the hub's minimum
(`Compatible=False`, `fleet.minOperatorVersion`, by default the hub's own version) take no new
agents. The remaining clusters are filled in
an order seeded by the agent's UID, so agents spread across the fleet. When fewer clusters are
eligible than asked for, the `Placed` condition says how many, and why the others were excluded.

## Full status from each cluster (F3)

Each placed agent's `status.placement.clusters[]` now carries the spoke agent's own `conditions`,
`observedGeneration`, the spoke's `operatorVersion` and `lastReportTime`, beside the scalar
`phase`, `ready` and `endpoint` OCM feeds back.

How it gets there:
- The spoke's operator (the chart's `fleet.spoke` profile) writes a `PlacedAgentReport` per placed
  agent into its own cluster namespace on the hub.
- It authenticates as OCM's `agentidp-fleet-reporter` add-on. The FleetCluster reconciler enables
  the add-on on every recorded cluster and removes it, through the FleetCluster's finalizer, when
  the record is deleted.
- The add-on's hub permission is `CurrentCluster`: a RoleBinding to `agentidp-fleet-reporter` in
  that one namespace. So the hub still holds no spoke credential, and a cluster can write only its
  own reports.

The hub treats a report as the cluster's word:
- It ignores a report that names another agent, cuts messages to 1024 characters, and keeps at
  most 32 conditions and 16 KiB per cluster.
- It shows the conditions as `Unknown` (`ReportStale`) once a cluster has not reported for three
  minutes, and (`ClusterUnavailable`) while the cluster's FleetCluster is not Available.
- It never decides anything from a report: placement uses FleetCluster records, and Ready comes
  from OCM's feedback.

Requirements on the hub:
- OCM's add-on manager runs. It is on by default (`AddonManagement` in the ClusterManager).
- The chart's `agentidp-fleet-reporter-binder` lets that manager's service account bind the
  reporter's ClusterRole. `fleet.addonManagerServiceAccount` names the service account, and its
  default matches `clusteradm init`.
- Without either, everything else works and the per-cluster conditions stay empty.

After an API change, re-run the fleet bootstrap so every spoke gets the new CRDs. Helm never
upgrades CRDs, and a spoke on an older CRD rejects what the hub now sends.

## Karmada as a second backend (F4)

A FleetCluster can record a Karmada member instead of an OCM ManagedCluster:

```yaml
spec:
  backend: {karmada: {cluster: spoke-eu, uid: <the Karmada Cluster's metadata.uid>}}
  jurisdiction: EU
  region: eu-west
```

The hub's scheduler treats Karmada and OCM members alike, so one agent may span both. Karmada
only delivers:
- **Templates:** the agent's graph is written to karmada-apiserver as resource templates.
- **Agent policy:** a PropagationPolicy names the chosen clusters exactly, with `propagateDeps` on.
  A ResourceInterpreterCustomization reads the agent's namespaced dependencies from an annotation
  the operator sets, so a Workspace or GuardrailPolicy shared by several agents travels to the
  union of their clusters.
- **Tenant policy:** the cluster-scoped Tenant has its own ClusterPropagationPolicy. Each agent
  records its share in an annotation, and the cluster list is their union.
- **Status:** each member copy's whole status comes back through the agent's ResourceBinding,
  bounded as the OCM reports are. No reporter add-on is needed.

Trust rules for Karmada members:
- **Pull mode only.** A Push-mode Cluster keeps the member's credentials on the control plane, and
  its record goes `Ready=False/PushModeRefused`. The Karmada lane registers members with
  `karmadactl register` (least privilege since v1.12) and runs the agent with
  `--report-secrets=None`.
- **The identity is pinned by uid.** A member's agent can delete its Cluster and register again
  under the same name. The record then goes `Ready=False/IdentityChanged`: agents already there
  stay, nothing new is placed. A fleet admin re-approves by recording the new uid; the uid is the
  only part of the backend that may change.

Karmada keeps what a deleted policy propagated, so withdrawal deletes templates, not only
policies:
- an agent's own template goes when it is withdrawn;
- the last agent of a tenant takes the Tenant template;
- the last agent of a namespace takes the namespace template, and with it the shared templates
  inside.

Setup:
- The hub needs the karmada-apiserver kubeconfig in a Secret named by
  `fleet.karmada.kubeconfigSecret`; without it, Karmada records report `BackendNotConfigured`.
- `make fleet-up-karmada` (`hack/fleet/bootstrap-fleet-karmada.sh`) builds the lane on kind, with
  Karmada v1.19.0 on the hub cluster. It uses the OCM lane's spoke names, so the fleet specs run
  unchanged against either lane, one lane at a time.
- **The operator's Karmada identity.** It is not an admin. `config/karmada/operator-rbac.yaml`,
  applied to karmada-apiserver, creates the `agentidp-operator` ServiceAccount in `karmada-system`
  (Karmada does not sync that namespace to members), a token Secret, and a ClusterRole that allows:
  - writing templates of the kinds a placed agent carries, and their namespaces;
  - writing PropagationPolicies and ClusterPropagationPolicies;
  - applying the one interpreter (`agentidp-managedagent`);
  - reading member Clusters and ResourceBindings.

  It cannot register, join or delete clusters, write Works, read Secrets, or change RBAC. Build the
  hub Secret's kubeconfig from that token. The Karmada lane does this, and fails if `kubectl auth
  can-i` shows the identity is any wider. Rotate by deleting the token Secret.
