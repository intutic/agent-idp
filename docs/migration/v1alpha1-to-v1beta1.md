# Upgrading across the v1alpha1 → v1beta1 promotion

`platform.agentidp.io/v1alpha1` became `platform.agentidp.io/v1beta1` on 2026-09-22. The API
is **field-identical**: nothing was renamed, removed or re-typed, and no conversion webhook
exists, because there is nothing to convert. Only the version string changed.

That sounds like a no-op upgrade. It is not, and the two reasons below were both found by
doing it on a live cluster rather than by reading about it.

## Why this was a hard cut, not a deprecation window

The project had **no releases and no installed base** when the promotion happened, so serving
both versions for a deprecation window would have meant maintaining 3,400 lines of duplicated
types for nobody. The compatibility promise starts here: v1beta1 is the first version anyone
can depend on, which is what beta is supposed to mean.

If you installed from git before that date, you are the case this document is for.

## 1. The API server will refuse the new CRDs

```
CustomResourceDefinition "workspaces.platform.agentidp.io" is invalid:
  status.storedVersions[0]: Invalid value: "v1alpha1": missing from spec.versions;
  v1alpha1 was previously a storage version, and must remain in spec.versions until a
  storage migration ensures no data remains persisted in v1alpha1 and removes v1alpha1
  from status.storedVersions
```

Kubernetes refuses to forget a version it may still hold data in. Two ways through:

**If the objects are disposable** (a dev or CI cluster — this is what we do):

```sh
kubectl get crd -o name | grep platform.agentidp.io | xargs kubectl delete
kubectl apply -f charts/agent-idp/crds/
```

**Deleting the CRDs deletes every object of those kinds.** Every ManagedAgent, Tenant,
ToolBinding, MemoryBinding — all of it. Do not run that against anything you care about.

**If the objects matter**, migrate storage before switching: back up (`kubectl get <kind> -A
-o yaml`), read each object and write it back so it is persisted at the new version, then
remove `v1alpha1` from `status.storedVersions`. `kube-storage-version-migrator` automates
this. We have not exercised that path — no cluster needed it — so treat it as the documented
approach rather than a tested one.

## 2. `helm upgrade` fails before it starts

```
Error: UPGRADE FAILED: unable to build kubernetes objects from current release manifest:
  resource mapping not found for name: "default-guardrails" ... no matches for kind
  "GuardrailPolicy" in version "platform.agentidp.io/v1alpha1"
```

Helm re-parses the **previous** release's stored manifest before computing an upgrade, and
that manifest still names v1alpha1 objects the cluster no longer serves. The chart being
correct does not help; the stored history is what breaks.

- **Dev clusters:** `helm uninstall` then `helm install` — except that the uninstall can fail
  the same way, for the same reason, and leave the release wedged in `uninstalling` with every
  workload still running. Recovering from that means deleting Helm's own records and letting a
  fresh install adopt the live objects:

  ```sh
  kubectl -n agentidp-system delete secret -l owner=helm
  helm install agentidp charts/agent-idp -n agentidp-system -f charts/agent-idp/dev-values.yaml
  ```

  Helm 3 adopts existing resources that already carry its release metadata, so nothing is
  recreated. Release history is lost, which does not matter on a dev cluster.
- **Anywhere else:** the [`helm mapkubeapis`](https://github.com/helm/helm-mapkubeapis)
  plugin rewrites the stored release metadata in place, which is what it exists for. Again,
  documented rather than tested here.

## 3. The old webhook registrations survive the reinstall

After the fresh install, the cluster held **both** sets: 7 v1beta1 webhooks and 7 v1alpha1
ones, in the same ValidatingWebhookConfiguration. Helm adopted the existing object and merged
into it rather than replacing it wholesale, and the stale entries came along.

They are inert while nothing serves v1alpha1 — their rules match an apiVersion the CRDs no
longer offer, so the API server never calls them. That is luck, not design: the moment any
CRD serves v1alpha1 again, those entries point at paths the operator does not have, and at
`failurePolicy: Fail` that rejects the request.

Delete the configurations and let Helm recreate them:

```sh
kubectl delete validatingwebhookconfiguration agentidp-validating-webhook-configuration
kubectl delete mutatingwebhookconfiguration agentidp-mutating-webhook-configuration
helm upgrade agentidp charts/agent-idp -n agentidp-system -f charts/agent-idp/dev-values.yaml
```

Check the result rather than assuming it — `kubectl get validatingwebhookconfiguration -o json`
should show only v1beta1 paths. Note that this `helm upgrade` succeeds, because by now the
stored release manifest no longer mentions v1alpha1 either.

## What to change in your own manifests

`apiVersion: platform.agentidp.io/v1alpha1` → `apiVersion: platform.agentidp.io/v1beta1`.
That is the whole change. Every kind, field and value is otherwise identical, so a
search-and-replace across your manifests is sufficient and safe.

Watch out for the neighbouring groups that legitimately stay on v1alpha1 and must not be
caught by that replace: `kagent.dev/v1alpha1`, `argoproj.io/v1alpha1`,
`agentgateway.dev/v1alpha1`, `spire.spiffe.io/v1alpha1`. Anchor on
`platform.agentidp.io/v1alpha1`.
