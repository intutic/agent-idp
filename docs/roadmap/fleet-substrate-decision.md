# Fleet substrate: Open Cluster Management, not Karmada

Written 2026-10-21, after the fact. The AOS Buildout Plan (Part II, Phase 3) narrowed fleet sync
to Open Cluster Management (OCM) or Karmada and said to decide by spike. OCM was chosen and built
in M23 (2026-09-22), but the only comparison written down was OCM against vcluster, for tenant
isolation ([trigger-gated-evaluation.md](trigger-gated-evaluation.md)). This record sets down the
OCM-versus-Karmada choice. It checks that choice against the plan's own criteria and against what
each project looks like today.

## Decision

Keep OCM (`OCM_VERSION=v1.3.1`, `hack/versions.env`) as the fleet substrate. Don't add Karmada,
and don't spike it again unless one of the triggers at the end fires.

## What the platform uses from OCM

All of it lives in `pkg/fleet` and `internal/controller/fleet_placement.go`, gated by M23, M23a and
M23b:

- **ClusterClaims for jurisdiction, region and tenant reservation.** Each spoke declares
  `jurisdiction`, `region` and, optionally, a reserved tenant as ClusterClaims
  (`hack/fleet/bootstrap-fleet*.sh`). A hub Placement selects on them: the user's claims are merged
  with two platform-owned claims that always win (`claimRequirements`). `Tenant.residency` and
  `ProviderPolicy.deniedJurisdictions` are therefore enforced where the agent runs.
- **ManagedClusterSet plus Placement** to choose clusters. A tenant in `isolationMode: cluster`
  gets a reserved set and claim, exclusive both ways.
- **ManifestWork with feedback rules.** A ManifestWork carries a placed agent's object graph to
  each selected spoke, and three scalars come back: phase, the Ready status and the endpoint.
- **Pull-based work agents (klusterlet).** The spoke pulls its work from the hub, and the hub holds
  no credential for any spoke.

## The plan's criteria, checked

| Criterion (from the plan) | OCM | Karmada, as of 2026-10-21 | Verdict |
|---|---|---|---|
| No spoke credentials on the hub, at jurisdictional trust boundaries | The klusterlet pulls its work; the hub holds no spoke kubeconfig | **Push mode** keeps each member cluster's credentials on the control plane. **Pull mode** (karmada-agent) avoids that, but its agent identity was over-privileged before v1.12.0 (CVE-2024-56513, CVSS 4.0 8.7: a compromised agent could reach other members' resources) | Both can meet it. In OCM it is the only mode; in Karmada it is an option with a recent CVE history. The plan's "Karmada is push-based" is now only half true |
| Model jurisdiction naturally | ClusterClaims: a property each cluster declares about itself, selectable by a Placement | Cluster labels plus `spec.region`, `zone` and `provider`, selected by a PropagationPolicy's cluster affinity | Both work. OCM's claim model fits the platform's "the cluster declares where it is" shape, and it is what M23a gates |
| Status for custom CRDs back on the hub | Feedback rules return scalars only (the `RawFeedbackJsonString` gate aside). We feed back three fields, which is all a hub ManagedAgent shows | ResourceInterpreter customizations (Lua or webhook) aggregate richer status | **Karmada is stronger.** We live with the limit, since the spoke keeps full conditions and the hub needs a summary |
| Maturity and adoption | CNCF Sandbox since 2021-11-09; latest v1.4.0 (2026-10-07); about 1.1k stars on its core repo | CNCF **Graduated** on 2026-09-03 (Incubating since 2023-12-12); latest v1.19.0 (2026-08-31); about 5.7k stars | **Karmada is ahead,** further than the plan said: it graduated after the plan was written |
| Fit with the rest of the platform | It already carries `Tenant.isolationMode: cluster` and residency-aware placement, both gated live | Would mean two multi-cluster systems, or a rewrite of M23, M23a and M23b | OCM: switching now buys nothing the platform needs |

## Why OCM still wins

1. **Its one mode is the safe one.** Pull-only means no hub-side spoke credentials, by
   construction. A jurisdictional boundary is where the platform most needs that, and with OCM no
   option can get it wrong.
2. **It is built and gated.** Placement, reserved tenant clusters and residency are end-to-end
   tested on OCM. Karmada would duplicate that work for a status-aggregation gain the hub does not
   use.
3. **Karmada's advantages are real, but not ones we need.** Graduation and adoption matter for
   the CNCF story, but OCM is itself a CNCF project, so the "neutral governance" argument holds
   either way. Richer status aggregation matters only if the hub ever needs a spoke's full
   conditions.

## What this costs, honestly

- **OCM's vocabulary leaks into the API.** `ManagedAgent.spec.placement` names an OCM
  `clusterSet`, and `PlacementClaim` is documented as an OCM ClusterClaim. Moving to Karmada would
  change those fields, not just the implementation behind them.
- **Spokes assert their own claims.** A ClusterClaim is written on the spoke, so jurisdiction
  rests on the spoke's administrators plus the hub's decision to accept the cluster. Both
  projects support hub-set cluster labels as the alternative. We have not needed one, since every
  spoke is ours, but a fleet with spokes run by third parties should revisit it.
- **Pin drift.** OCM v1.4.0 (2026-10-07) is out; we run v1.3.1. That is an ordinary pin review, not
  a reason to switch.

## Revisit if

- The hub needs a spoke's full status (conditions, not three scalars), and the
  `RawFeedbackJsonString` gate does not cover it.
- An adopter already runs Karmada and asks for the platform to run on it.
- Spokes come to be run by parties other than the hub's operators. Then reconsider who asserts
  jurisdiction (spoke claims or hub labels) before reconsidering the substrate.

Sources:
[Karmada on CNCF](https://www.cncf.io/projects/karmada/) ·
[OCM on CNCF](https://www.cncf.io/projects/open-cluster-management/) ·
[CVE-2024-56513](https://nvd.nist.gov/vuln/detail/CVE-2024-56513) ·
[Karmada security self-assessment](https://tag-security.cncf.io/community/assessments/projects/karmada/self-assessment/) ·
releases: `gh release list -R karmada-io/karmada`, `-R open-cluster-management-io/ocm`.
