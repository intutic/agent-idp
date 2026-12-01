# Issue: deleting a Pull member's Cluster can leave a Work's finalizer for good

Posted 2026-12-01 as [karmada-io/karmada#8137](https://github.com/karmada-io/karmada/issues/8137),
in Karmada's bug-report form and referencing #7147. Found on the Karmada fleet lane, 2026-12-01 (M23d,
[fleet.md](../guides/fleet.md)). Reproduced twice in a row on Karmada v1.19.0; neither 1.19.1's
nor 1.19.2's changelog mentions it. The substance of what was posted:

---

**Title:** Deleting a Pull-mode Cluster can deadlock: the agent loses its Role before it clears its Works' finalizers

**What happened**

We deleted a Pull-mode member's Cluster with `kubectl delete cluster <name>` on karmada-apiserver
v1.19.0. The Cluster stayed in deletion for good:

- the cluster controller logged `Requeuing operation until execution space deleted` every ten
  seconds;
- `karmada-es-<name>` stayed Terminating, held by one Work with the
  `karmada.io/execution-controller` finalizer and a deletionTimestamp. The workload it carried (a
  Namespace) was already gone from the member;
- the member's karmada-agent logged, every few seconds: `works.work.karmada.io is forbidden: User
  "system:karmada:agent:<name>" cannot list resource "works" in API group "work.karmada.io" in the
  namespace "karmada-es-<name>"`;
- the Role and RoleBinding `system:karmada:<name>:agent-work` were gone from `karmada-es-<name>`.

The namespace controller deletes the execution space's Role along with the rest of its content.
After that, the agent cannot read or update the Works it still has to finalize. In our runs the
Work had been created about five seconds before the Cluster was deleted.

**What we expected**

The Cluster to go once its workloads were withdrawn, as it does when the agent clears every Work
before the Role goes.

**Workaround**

`karmadactl unregister` deletes the Works before the Cluster (`EnsureWorksDeleted`; its comment
names this cause), which is what we now document. A Cluster already stuck needs its Works'
finalizers cleared by hand.

**Possible fixes**

Keep the agent's Work grant until the Works are gone. For example, the cluster controller could
remove the execution space only after its Works are finalized. Or it could protect the
`agent-work` Role and RoleBinding with a finalizer until then.

**Environment**

Karmada v1.19.0 (karmadactl init), members registered with `karmadactl register` in Pull mode,
kind v1.36 clusters.
