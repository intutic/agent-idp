# Running on OpenShift

The chart installs on OpenShift and OKD with Helm, under the default `restricted-v2` security
context constraints. There is no OLM bundle ([provider-hub.md](../roadmap/provider-hub.md),
Decisions). Checked on OKD 4.22 (OpenShift Local, OKD preset) on 2026-11-13: the operator,
MinIO and Dex ran with user IDs from their namespace's range, the API answered through its Route,
and a TrueForge `SandboxService` ran a command in a sandbox as the sandbox namespace's user.

## What the platform does on its own

- **User and group IDs.** On a cluster that serves `security.openshift.io/v1`, the operator
  leaves `runAsUser`, `runAsGroup` and `fsGroup` unset on the pods it renders (sandbox servers,
  sandboxes, a pool's model sync), and the chart does the same for MinIO and Dex. The SCC assigns
  them from the namespace's range. The operator logs `OpenShift detected` at start.
- **A Route to the API.** `apiServer.route.enabled: true` renders a passthrough Route, so TLS
  ends at the API itself. Leave `route.host` empty to let the router name it.

## What you set

OpenShift's network plugin, OVN-Kubernetes, serves no `CiliumNetworkPolicy`. The pods that read
the Kubernetes API (sandbox servers, endpoint pickers, runtime connectors) need a plain
NetworkPolicy to the API server's endpoints instead, on their port (6443 on OpenShift, not 443):

```bash
kubectl -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{range .items[*].endpoints[*]}{.addresses[0]}{"\n"}{end}'
```

```yaml
networkPolicy:
  apiServerEgress:
    mode: cidr
    cidrs: ["192.168.126.11/32"]   # one /32 per address above
    port: 6443
apiServer:
  externalURL: https://agentidp-api-agentidp-system.apps.example.com
  route: {enabled: true}
dex:
  enabled: true
  connectors: [...]                # Dex will not start without connectors or devUsers
```

Left at `mode: cilium`, the operator logs an error at start and those resources fail to
reconcile, each naming `CiliumNetworkPolicy`. The chart refuses to render with `dex.enabled` and
neither `dex.connectors` nor `dex.devUsers`.

## Beside Open Data Hub or OpenShift AI

The platform runs beside an Open Data Hub 3.6 operator and its `DataScienceCluster`.
`kubectl get platforminventory cluster -o yaml` lists it as `open-data-hub`: whether
`DataScienceCluster` v3 is served and whether `openshift-operators/opendatahub-operator-controller-manager`
is Available. The platform creates no Open Data Hub objects and reads none.

Checked with Open Data Hub's Kueue, Ray and pipelines components `Removed`. With its Kueue
`Managed`, both installs would own Kueue's cluster-scoped objects; this has not been tried.

## Not checked on OpenShift

- kagent and Agent Substrate: Substrate's node agent needs privileged host access, which means a
  custom SCC. Sandboxed agents and Substrate-class sandboxes are untested here.
- gVisor: the checked sandbox ran with the default runtime (`runtime: runc`). OpenShift
  sandboxed containers (Kata) is the platform's own option; the platform does not map to it yet.
- Webhooks, which need cert-manager (on OpenShift, the cert-manager Operator).
