# Sandbox Provider Contract, v1alpha1

A sandbox provider outside this repository runs the sandboxes of a `SandboxService` on a
`SandboxClass` of provider `external`. The platform's core imports nothing of it: the two meet
through two custom resources the provider defines, a Secret, and the exec daemon's protocol. This
is Cluster API's infrastructure-provider shape: a template the admin writes and an object per
machine the platform creates. KubeVirt (`providers/kubevirt`) is the first provider.

v1alpha1 covers the sandboxes of a Native `SandboxService` (the platform's sandbox API; [Harbor](../guides/harbor.md) is its first client).
A `ManagedAgent` naming an external class is refused: harnesses are not part of this version.

## The class

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: kubevirt-ubuntu}
spec:
  provider: external
  isolation: Sandboxed            # what the admin asserts, as for any class
  external:
    controllerName: kubevirt.sandbox.agentidp.io
    templateRef: {apiGroup: kubevirt.sandbox.agentidp.io, kind: KubeVirtSandboxTemplate, name: ubuntu}
```

`templateRef` has no version (Cluster API's convention): the version is read from the CRD.

## What the provider defines

Two CRDs in one API group:

| | The template kind | The sandbox kind |
|---|---|---|
| Name | any, ending in `Template` (`KubeVirtSandboxTemplate`) | the template kind without `Template` (`KubeVirtSandbox`) |
| Scope | Cluster | Namespaced |
| Written by | the platform admin | the platform's sandbox server, one per sandbox |
| Spec | `spec.template.spec`: the provider's own fields | the template's `spec.template.spec`, plus `spec.sandbox` (below) |

Both CRDs carry:

- the label `sandbox.agentidp.io/v1alpha1`, whose value lists the CRD's versions that implement
  this contract, joined by `_` (`v1alpha1`, or `v1alpha1_v1beta1`). The platform uses the first
  one the API server serves;
- the annotation `sandbox.agentidp.io/controller: <namespace>/<Deployment>`, naming the provider's
  controller. A class is Ready only while that Deployment is Available.

## A sandbox

The platform creates the sandbox object in the service's namespace, named `nsbx-<uuid>`, labelled
`platform.agentidp.io/native-sandbox: <service>`, with:

```yaml
spec:
  <the template's spec.template.spec>
  sandbox:
    tokenSecretName: <service>-sandbox-token   # a Secret in this namespace, key "token"
    execImage: <registry>/sandbox-exec@sha256:...   # the platform's exec daemon
    image: docker.io/library/python:3.12       # optional: the caller's image
    env: {KEY: value}                          # optional
    user: NonRoot                              # NonRoot | Root
    resources: {requests: {...}, limits: {...}} # optional, the service's spec.resources
    podLabels: {platform.agentidp.io/sandbox-service: <service>}
```

The provider:

1. runs an isolated machine that serves the exec daemon's protocol (`pkg/sandboxexec`: `POST
   /exec`, `PUT /files`, `GET /files`, `GET /healthz`) on a TCP address, accepting only the bearer
   token in `tokenSecretName`. The simplest way is to run `execImage`'s `sandbox-exec serve` in
   it, with `SANDBOX_EXEC_TOKEN_FILE`;
2. labels every pod it makes for the sandbox with `podLabels`: the service's NetworkPolicies
   select on them, admitting only the service's server to the daemon, and setting the sandbox's
   egress;
3. reports `status.ready: true` and `status.address: <host>:<port>` once the machine runs at that
   address, or `status.failureMessage` when the sandbox cannot run (an `image` it cannot run is
   one). The daemon may still be starting: the platform's sandbox server waits until it accepts a
   connection before the first command. A provider must not wait for the daemon by probing it from
   the node (a kubelet readiness probe): the service's NetworkPolicy admits only its server to the
   daemon's port, and a CNI that applies it to host traffic would keep such a probe failing;
4. removes everything it made when the object is deleted.

It may refuse what it cannot do through `status.failureMessage`: a VM provider refuses `image`.

The platform deletes the object after the service's idle TTL with no use, counted from when its
server first reaches the sandbox's daemon (a sandbox still booting its daemon is kept; one never
reached goes 30 minutes after its TTL); the provider does not time sandboxes out.

`env` never holds the exec daemon's own settings (`SANDBOX_EXEC_*`) or control characters: the
platform refuses them. A provider still sets its own daemon settings after the caller's variables,
so they win.

## RBAC

The provider ships a ClusterRole labelled `sandbox.agentidp.io/aggregate-to-operator: "true"`:

```yaml
rules:
- {apiGroups: [kubevirt.sandbox.agentidp.io], resources: [kubevirtsandboxtemplates], verbs: [get, list, watch]}
- {apiGroups: [kubevirt.sandbox.agentidp.io], resources: [kubevirtsandboxes], verbs: [get, list, watch, create, patch, delete]}
```

The chart's `agentidp-sandbox-providers` ClusterRole aggregates every such role and binds it to
the operator, which then grants each service's server a Role on the sandbox kind in its own
namespace.

## Conformance

`make sandbox-conformance CLASS=<name>` runs `cmd/sandbox-conformance` against a live cluster,
through a Native `SandboxService` on the class, and writes `docs/conformance/sandbox/<class>.yaml`.
It checks any class, in-tree or external:

| Check | What passes |
|---|---|
| start | a sandbox is ready within the timeout |
| exec | a command's exit code, stdout and stderr come back |
| workdir-env | the working directory and the request's environment apply |
| timeout | a command over its timeout is stopped and says so |
| files | a 1 MiB file goes in and comes back byte for byte |
| output-cap | output past the cap is cut and marked truncated |
| kernel | a `Sandboxed` class's kernel release differs from its node's |
| egress | with egress None an HTTPS request to a public host gets no answer; with Internet it does |
| metadata | with egress Internet, no cloud metadata server (GCE by name and address, AWS, Azure) answers its instance ID: on a cloud node it hands out the node's credentials |
| isolation | two sandboxes cannot reach each other, at the addresses the cluster reaches them at |
| max-sandboxes | one sandbox over `maxSandboxes` is refused with 429 |
| ttl | an idle sandbox is gone after its TTL |
| delete | a deleted sandbox leaves no object |
| concurrency | five sandboxes start and run at once |

Optional profiles: `images` (a sandbox from a caller's image) and `suspend`.
