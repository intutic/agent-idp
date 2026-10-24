# TrueForge on the platform

[TrueForge](https://github.com/truefoundry/trueforge) (MIT) is TrueFoundry's agent server: it
holds sessions, runs turns as a loop over a model and tools, and streams their events. The
platform works with it both ways:

- **TrueForge as a harness.** A `ManagedAgent` of type `TrueForge` runs TrueForge in the agent's
  sandbox, behind the Agent Runtime Contract. It gets the platform's model, its bound tools and
  its guardrails, and talks to its callers over A2A like any other agent.
- **The platform as TrueForge's sandbox.** A `SandboxService` serves TrueForge's sandbox
  provider contract from gVisor sandboxes, so a TrueForge deployment of your own runs its
  agents' code on the platform.

## TrueForge as a harness

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: forge, namespace: team-a}
spec:
  harness: {type: TrueForge}
  sandbox: {enabled: true, scope: session}
  model: {backend: ExternalAPI, provider: anthropic, model: claude-sonnet-5-5, apiKeySecret: anthropic-key}
  tools:
  - {name: search, kind: RemoteMCPServer, toolBindingRef: search}
```

The `harness-trueforge` image (`TRUEFORGE_VERSION` in `hack/versions.env`) runs TrueForge
standalone, on localhost only, with its SQLite database in the workspace so its sessions survive
a hibernation. Its adapter (`images/arc-shim/arc_trueforge.py`) wires it to the platform:

- **Sessions.** One TrueForge session per conversation. The platform's system message becomes
  its instructions.
- **Model.** The agent's model is a TrueForge `custom` provider pointed at the guardian, carrying
  the session header.
- **Tools.** The bound tools are one preloaded MCP server, the shim's local one.
- **Turns.** A turn's events (text, reasoning, tool calls and results) become the task's steps.
  Cancelling the task cancels the turn.

TrueForge's own sandbox, web search, user questions and generative UI are off: the agent already
runs in the platform's sandbox, and a task's caller answers nothing mid-turn. A model call held
for approval waits at the guardian and shows on the task (Agent Runtime Contract 0.3, §3a).

## The platform as TrueForge's sandbox

TrueForge's `truefoundry` sandbox provider speaks a small HTTP contract:

- `POST /exec` runs a command and answers its exit code and output;
- `POST /files/upload` writes a file;
- files are read back through `exec`.

A `SandboxService` serves that contract:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: forge-sandboxes, namespace: sandboxes}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}       # TrueForge's tenant: its sandbox ids are acme.<uuid>
  callers: [trueforge]                # the namespaces whose pods may call it
  idleTTLSeconds: 1800
  maxSandboxes: 20
  egressCIDRs: [10.40.0.0/16]         # none: no egress at all
  tenantRef: acme                     # the platform Tenant its sandbox seconds bill to
```

`status.url` is the address to configure in TrueForge as its sandbox server. In TrueFoundry mode
that takes four settings:

- `TRUEFOUNDRY_SANDBOX_ENABLED=true`;
- `TRUEFOUNDRY_SANDBOX_PROVIDER=truefoundry`;
- `TRUEFOUNDRY_SANDBOX_SERVER_URL=<status.url>`;
- `TRUEFOUNDRY_SANDBOX_SETTINGS='{"nats_bridge_url":"unused"}'`. The field is required and is
  used only by Code Mode, which isn't served.

What it runs:

- **Sandboxes.** Each one is a SandboxClaim on the service's agent-sandbox warm pool: a gVisor
  pod (`spec.runtime`), non-root, with no service account token, its root at `/workspace`. Its
  image is `spec.image`; the default carries the shell, GNU coreutils and Python that TrueForge's
  client uses.
- **Lifecycle.** TrueForge names its sandboxes itself and never deletes them. A sandbox starts on
  its first command and is deleted once it has been idle for `idleTTLSeconds`. A command for a
  new sandbox past `maxSandboxes` is refused.
- **Commands** run through the Kubernetes exec API, so nothing in the sandbox listens on the
  network. A command past its timeout is killed in the sandbox (`timeout -s KILL`), not just
  abandoned.
- **Access.** TrueForge's client sends no credential, so the service admits only pods in
  `callers`, by NetworkPolicy. It also refuses a sandbox id of any tenant but `tenantName`. Put
  the service in a namespace of its own: its server may exec into any pod there.
- **Metering.** Every running sandbox's seconds go to the usage store as `sandbox_seconds`,
  under the agent `ss-<namespace>-<service>` and billed to `tenantRef`.

Not served: TrueForge's Code Mode, which reaches a sandbox over a NATS bridge whose contract isn't
documented. Its calls fail with an error. See
[`docs/roadmap/deferred.md`](../roadmap/deferred.md).

### Configuring TrueForge to use it

TrueForge 0.180.0 configures its `truefoundry` provider only in TrueFoundry mode, and its client
sends no credential. Standalone configuration and an optional bearer token are proposed upstream
([trueforge-upstream-draft.md](../ecosystem/trueforge-upstream-draft.md)). Until they ship, the
service serves callers inside the cluster only. Exposing it beyond the cluster waits on the token
(deferred.md).

## Testing

- **TrueForge as a harness:** conformance on the pinned image (`hack/harness-conformance.sh`,
  ARC-1 to ARC-21), and the catalog matrix (M30, M25b).
- **The sandbox service:**
  - unit tests in `pkg/sandboxserver` cover the contract, tenancy, limits, uploads and timeouts;
  - envtest covers the render, readiness and metering;
  - **M44** (fast lane) drives the contract from a caller namespace: sandbox start, env, cwd and
    exit codes, an upload read back as TrueForge reads files, a kill at timeout, no egress,
    another tenant refused, a non-caller blocked, billing, and idle deletion;
  - **M44b** (nightly) runs TrueForge's own `TFYSandboxProvider` from the pinned
    `@truefoundry/trueforge-core` against the service.
