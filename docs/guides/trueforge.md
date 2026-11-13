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

- **Tool approvals.** With `TRUEFORGE_REQUIRE_APPROVAL` in the class's or agent's harness env
  (TrueForge's selectors for the bound tools, comma-separated: `@all`, `@write`, `@destructive`, or
  tool names), a turn that wants such a tool stops. The task is `input-required`, its status naming
  the tool calls (`agentidp.input`). The caller answers on the task with
  `{"agentidp.input": {"verdict": "approve" | "deny", "reason"}}`, and the turn resumes with
  TrueForge's own `user.tool_approval`. An unanswered question fails the turn after
  `TRUEFORGE_APPROVAL_WAIT_SECONDS` (default an hour).

TrueForge's own sandbox, web search, user questions and generative UI are off: the agent already
runs in the platform's sandbox. A model call held for approval waits at the guardian, and the task
is `input-required` until an approver decides
([async-tasks-and-approvals.md](async-tasks-and-approvals.md)).

## The platform as TrueForge's sandbox

TrueForge's `truefoundry` sandbox provider speaks a small HTTP contract:

- `POST /exec` runs a command and answers its exit code and output;
- `POST /files/upload` writes a file;
- files are read back through `exec`.

A `SandboxService` serves that contract. Its sandboxes are agent-sandbox pods, or with
`className` set Agent Substrate actors that are suspended while idle, their memory and processes
kept ([sandbox-classes.md](sandbox-classes.md#sandbox-services-on-a-class)):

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
- `TRUEFOUNDRY_SANDBOX_SETTINGS='{"nats_bridge_url":"<status.codeModeURL>"}'` with `codeMode: true`
  (below), or any value without it: the field is required, and only Code Mode uses it.

What it runs:

- **Sandboxes.** Each one is a SandboxClaim on the service's agent-sandbox warm pool: a gVisor
  pod (`spec.runtime` names the RuntimeClass, or the one `operator.env.runtimeClassNames` maps it
  to), non-root, with no service account token, its root at `/workspace`. Its
  image is `spec.image`; the default carries the shell, GNU coreutils and Python that TrueForge's
  client uses.
- **Lifecycle.** TrueForge names its sandboxes itself and never deletes them. A sandbox starts on
  its first command and is deleted once it has been idle for `idleTTLSeconds`. A command for a
  new sandbox past `maxSandboxes` is refused.
- **Commands** run through a small daemon in each sandbox (`sandbox-exec`, copied in by an init
  container, so any image works), which answers only the server, with the service's own token. The
  server holds no `pods/exec`. A command past its timeout is killed with everything it started. The
  result is its stdout, then its stderr: TrueForge base64-decodes downloads from it.
- **Access.** By default the service admits only pods in `callers`, by NetworkPolicy:
  TrueForge 0.180.0's client sends no credential. With `auth`, a caller must also present a
  credential as its bearer: one of the keys in `apiKeySecretRef`, or a projected service-account
  token (audience `agentidp-sandbox`) of one of `serviceAccounts`, which the server checks against
  the cluster's own issuer. Every sandbox id of a tenant other than `tenantName` is refused.
- **Outside the cluster.** `expose: true` (which needs `auth`) also serves it on the shared
  Gateway at `/sandbox/<namespace>/<name>/`; `status.externalURL` is the address.
- **Metering.** Every running sandbox's seconds go to the usage store as `sandbox_seconds`,
  under the agent `ss-<namespace>-<service>` and billed to `tenantRef`.
- **Code Mode.** With `codeMode: true` the service runs its own NATS server, one per service and
  so one per TrueForge tenant. TrueForge connects to its WebSocket (`status.codeModeURL`, its
  `nats_bridge_url`) and serves each session's tool calls on a subject of its own. Code a sandbox
  runs reaches the same NATS at `ws://localhost:4444`, through a relay in the sandbox's daemon, to
  NATS's plain port. Each port has its own user:
  - **TrueForge, on the WebSocket port**, connects without a credential (TrueForge's client sends
    none) and may do anything. Only pods in `callers` reach that port.
  - **A sandbox, on the plain port**, may only send requests on `sandbox.bridge.*.mcp` and read the
    replies.

  Code Mode is for a TrueForge running in the cluster: its NATS side carries no credential, so it
  is never served on the Gateway. The relay reads nothing of the protocol. The one detail of
  TrueForge's that it relies on is the request subject; a TrueForge bump is gated on M44's Code
  Mode spec, like any pin.


### Configuring TrueForge to use it

TrueForge 0.180.0 configures its `truefoundry` provider only in TrueFoundry mode, and its client
sends no credential. Standalone configuration is asked for upstream in
[truefoundry/trueforge#466](https://github.com/truefoundry/trueforge/issues/466), and an optional
bearer token in [#1160](https://github.com/truefoundry/trueforge/issues/1160) (patch in
[trueforge-upstream-draft.md](../ecosystem/trueforge-upstream-draft.md)). Until a TrueForge release
sends a token, run the service without `auth`, for callers inside the cluster; with it, give
TrueForge's `authToken` one of the `apiKeySecretRef` keys.

## Testing

- **TrueForge as a harness:** conformance on the pinned image (`hack/harness-conformance.sh`,
  ARC-1 to ARC-21), the catalog matrix (M30, M25b), and **M43** (nightly): a tool approval asked
  of the task's caller, approved and denied on the task.
- **The sandbox service:**
  - unit tests in `pkg/sandboxserver` cover the contract, tenancy, limits, uploads and timeouts;
  - envtest covers the render, readiness and metering;
  - **M44** (fast lane) drives the contract from a caller namespace: sandbox start, env, cwd and
    exit codes, an upload read back as TrueForge reads files, a kill at timeout, no egress,
    another tenant refused, a non-caller blocked, billing, and idle deletion; and Code Mode: a
    sandbox's request through its relay gets the reply of a responder on TrueForge's side, while a
    subscription to other sessions' subjects is refused, and a non-caller doesn't reach TrueForge's
    side;
  - **M44b** (nightly) runs TrueForge's own `TFYSandboxProvider` from the pinned
    `@truefoundry/trueforge-core` against the service.
