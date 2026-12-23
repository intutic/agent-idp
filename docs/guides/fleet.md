# Running agents across a fleet of clusters

A hub cluster can place a `ManagedAgent` on member clusters instead of running it itself. The hub
decides where each agent runs, from its own records of the members. Open Cluster Management (OCM)
or Karmada then delivers the agent there, and the member's operator runs it as it would on the
hub. One fleet may mix both backends, and one agent may span them.

Why it is built this way: [fleet-substrate-decision.md](../roadmap/fleet-substrate-decision.md).
Moving off the old OCM Placement fields: [fleet-v2-placement.md](../migration/fleet-v2-placement.md).
Clusters run by someone else: [third-party-clusters.md](third-party-clusters.md).

## Recording a member cluster

Each member needs a `FleetCluster` on the hub. Only fleet admins write these: bind
`agentidp-fleet-admin` to them (with `agentidp-viewer` to read the rest). `agentidp-editor` and
`agentidp-admin` can read FleetClusters but not write them, since placement trusts what a record
asserts. Nobody but a cluster's own reporter add-on can write its `PlacedAgentReport`s.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: FleetCluster
metadata: {name: spoke-eu}
spec:
  backend: {ocm: {managedCluster: spoke-eu}}
  # or: {karmada: {cluster: spoke-eu, uid: <the Karmada Cluster's metadata.uid>}}
  jurisdiction: EU
  region: eu-west
  operator: Platform          # ThirdParty for a cluster you do not run
  # tenant: acme              # reserve it for one tenant with isolationMode: cluster
  labels: {tier: gold}        # anything a placement may select on
  # cordoned: true            # keep what runs here; place nothing new
```

The backend is fixed once set. On Karmada, only `uid` may change: that is how an admin
re-approves a member that registered again. A cluster with no record is never chosen. A record
reserved for a tenant is refused unless that Tenant exists.

`kubectl get fleetclusters` shows four conditions:

| Condition | Means | When False, the reason says why |
|---|---|---|
| `Available` | The backend can reach the cluster | `ManagedClusterNotFound`, `ManagedClusterNotAvailable`, `KarmadaClusterNotFound`, `KarmadaClusterNotReady`, `BackendNotConfigured` (Karmada with no connection), `BackendNotInstalled` |
| `Consistent` | What the cluster says about itself matches the record | `SpokeDisagrees`: its ClusterClaims (OCM), its registered region (Karmada), or a label on its ManagedCluster or Karmada Cluster that `spec.labels` sets differently. It takes no new agents, and an event is raised |
| `Compatible` | The cluster's operator is not older than the hub's minimum | `OperatorOutdated`: it takes no new agents; those there stay. `Unknown` (`OperatorVersionUnknown`) does not block |
| `Ready` | The scheduler may choose it | `IdentityChanged` (Karmada uid; frozen), `PushModeRefused`, `TenantNotFound` (reserved for a tenant that does not exist), `DuplicateBackend` |

Beside the conditions, the record's status shows:
- `observed`: the backend record's `uid`, and on Karmada its `syncMode`;
- `reported`: what the cluster says about itself, which is jurisdiction, region, tenant, operator
  version, its backend record's labels (other than OCM's and Karmada's own) and, on Karmada, its
  zones. The record asserts no zone, so zones are shown, not compared.

## Placing an agent

```yaml
spec:
  placement:
    numberOfClusters: 2
    clusterSelector:
      matchExpressions:
      - {key: fleet.agentidp.io/region, operator: In, values: [eu-west, ch-north]}
```

The selector matches a record's `labels`, plus labels derived from it:
`fleet.agentidp.io/jurisdiction`, `/region`, `/operator`, `/backend` (`ocm` or `karmada`) and
`/cluster-set`.

A cluster is eligible when its record is Ready and all of these hold:
- it is reserved exactly as the tenant requires;
- it is in the jurisdiction the tenant's residency requires;
- it is not in a jurisdiction the agent's ProviderPolicy lists in `deniedJurisdictions`;
- it is run by a third party only if the tenant allows that;
- it matches the selector;
- if the agent names a SandboxClass (`spec.sandbox.className`), the record lists that class in
  `spec.sandboxClasses`.

`spec.sandboxClasses` is the fleet admin's assertion, like `jurisdiction`. An OCM member also
claims the classes Ready there (ClusterClaim `sandbox-classes.agentidp.io`); they appear in the
record's `status.reported.sandboxClasses`. A class the record asserts that the member does not
report Ready is listed in `status.reported.sandboxClassesNotReady`: new agents naming it are not
placed there, and agents already there stay. Only a class checked since its last edit is
claimed, and a list longer than one claim's 1024 characters goes on in `sandbox-classes-1.agentidp.io`
up to `-4`; past that the list reads as incomplete and the hub stops flagging missing classes. The
claim is refreshed every minute, so the hub sees a change about two minutes late at most, and it
stays on a member whose operator is removed. A Karmada member has no channel for its classes, so
there the assertion stands alone. Classes do not travel with a placement: each member installs
its own from the chart. See [sandbox-classes.md](sandbox-classes.md).

Clusters already running the agent keep it while they stay eligible. A cordoned, inconsistent,
outdated or frozen cluster keeps its agents and takes no new ones.

When no FleetCluster qualifies at admission, the agent is admitted with a warning that says why.
It stays unplaced until one does. New clusters are taken in
an order seeded by the agent's UID, so agents spread out. When fewer are eligible than asked for,
the agent's `Placed` condition counts the rest by reason.

## What the hub shows

`status.placement.clusters[]` has one entry per cluster. Each entry holds:
- `cluster` and `backend`;
- `operator`, saying whose word the rest is;
- `applied`;
- the member copy's own `conditions` and `observedGeneration`.

OCM members report through the `agentidp-fleet-reporter` add-on, which the hub enables per record.
Karmada reflects status through the agent's ResourceBinding. Either way the hub bounds what it
copies (32 conditions, 1,024-character messages, 16 KiB per cluster), and it never places from it.

When the hub cannot currently hear from a cluster, it stops presenting what the cluster last said
as current. Each condition turns `Unknown` with the last reported status in its message:
- `ClusterUnavailable`: the cluster's FleetCluster is not Available;
- `ReportStale` (OCM): no report for three minutes. The reporter re-reports every minute.

Such a cluster's `ready` is `Unknown` too, so the agent is not Ready. Its `Placed` message names
the clusters the hub cannot hear from.

## Usage

A member that runs the metering pipeline (`metering.enabled`) reports each placed agent's usage
there: the billing-authoritative meters (tokens and cost from its LiteLLM, sandbox seconds, A2A
calls), summed by hour, for the last 25 hours including the current one. An OCM member puts it in
its PlacedAgentReport, a Karmada member in the agent's `status.reportedUsage`. The hub stores
each hour as one `member` row in `usage_events`, naming the FleetCluster and who runs it, and
replaces it with each later report until billing exports it. Before withdrawing an OCM placement it
stores the cluster's last report.

The hub's own totals leave member rows out. The platform API and console show them apart, by
cluster (`usage24h.memberReported`). Billing exports a member's hour once it has settled (ten
minutes after it ends), for the operators `TelemetryPolicy.spec.billing.memberReported` includes:
by default, clusters the platform runs and not third-party ones. Configure billing on the hub or on
the member, not both, or the usage bills twice.

## Operator versions

Each member reports the version of the Agent-IDP operator it runs:
- OCM: the member's operator keeps an `operator-version.agentidp.io` ClusterClaim, so the version is
  known as soon as the cluster joins.
- Karmada: there is no member-asserted property to carry it, so it comes from the agents placed
  there (`status.operatorVersion`, reflected by Karmada). A Karmada member's version is `Unknown`
  until its first agent is placed.

The hub's minimum is `fleet.minOperatorVersion`, by default the hub's own chart version. Upgrade
members first, then the hub.

## Setting up the hub

- **OCM:** `clusteradm init` on the hub, then join and accept each member. The chart's
  `fleet.addonManagerServiceAccount` must name OCM's add-on manager (its default matches
  `clusteradm init`), or the per-cluster conditions stay empty.
- **Karmada:** a Karmada control plane with Pull-mode members only. Apply
  `config/karmada/operator-rbac.yaml` to karmada-apiserver. Store a kubeconfig built from the
  `agentidp-operator` token in a Secret named by `fleet.karmada.kubeconfigSecret`.
- **Members:** the chart with `fleet.spoke: true` (see `hack/fleet/spoke-values.yaml`), and the same
  CRDs as the hub. Helm never upgrades CRDs, so apply `charts/agent-idp/crds/` on every member
  after an API change.

Secrets never travel with a placement. A member supplies its own model and tool credentials.

## Lanes

All three lanes run on kind, on top of the dev cluster from `hack/kind/bootstrap.sh`:

| Lane | Make target | Members | Specs |
|---|---|---|---|
| OCM | `make fleet-up` | `agentidp-spoke-eu`, `-us` (metered), `-acme` (reserved) | M23–M23g |
| Karmada | `make fleet-up-karmada` | the same three names, registered with Karmada | M23–M23g |
| Mixed | `make fleet-up-mixed` | the OCM lane, plus `agentidp-spoke-ch` on Karmada (jurisdiction CH, so no other spec places there) | M23–M23g, plus M23e |
| vCluster | `make fleet-up-vcluster` | the OCM lane, plus `agentidp-spoke-vc`, a vCluster on the hub's own nodes (jurisdiction SG) | M23–M23h, plus M23i |

The US spoke runs the metering pipeline (`METERED_SPOKES`, `hack/fleet/spoke-values-metered.yaml`)
for M23g.

The OCM and Karmada lanes share spoke names, so run them one at a time: `make fleet-down` in
between. It also deletes the hub's FleetCluster and ManagedCluster records of the spokes and their
namespaces; the next bring-up joins and accepts them afresh. Then run the specs:

```bash
make e2e-fleet
```

`make e2e-fast`, `make e2e-nightly` and `make e2e-full` leave the fleet specs out, so a fleet lane
left up does not stretch them past their time budgets.

A vCluster spoke (`hack/fleet/bootstrap-fleet-vcluster.sh`) is a tier below a dedicated cluster:
an OSS vCluster joins over OCM like any member and runs the operator in its spoke profile, but its
pods run on the host's nodes. It offers agent-sandbox classes (the host's RuntimeClasses are synced
into it, so gVisor works), never Substrate ones: Substrate's node agent belongs to the host. Assert
only agent-sandbox classes on its FleetCluster. The host reaches its API through a port-forward
that `make fleet-down` stops.

The Karmada lanes run `karmadactl` in a container on the kind network, and reach karmada-apiserver
from the host through a port-forward that `make fleet-down` stops. `hack/fleet/karmada-register.sh
NAME REGION` registers one member again (M23d uses it after deleting the member's Cluster); it
leaves the FleetCluster alone, so the record freezes until its new uid is recorded.

To remove a Karmada member for good, use `karmadactl unregister NAME`, not `kubectl delete
cluster`. Deleting a Pull member's Cluster terminates its execution space
(`karmada-es-<name>`), and with it the Role that lets the member's agent clear its Works there. A
Work it has not finished withdrawing by then keeps its finalizer for good, and so does the Cluster
(Karmada v1.19). The agent's log on the member then says it cannot list works. `unregister`
deletes the Works before the Cluster. If the Cluster is stuck already, clear the finalizers on the
Works left in `karmada-es-<name>`: once that Role is gone, nothing else can. Clear them only then,
or the member keeps what they placed. Its FleetCluster says `KarmadaClusterNotFound` once the
Cluster is gone, and its agents are placed elsewhere. The GKE fleet lane
(`hack/fleet/bootstrap-fleet-gke.sh`, OCM across real regions) passed M23, M23b, M23c, M23d and
M23f on Fleet v2: see [live-gke-lanes.md](../lanes/live-gke-lanes.md).
