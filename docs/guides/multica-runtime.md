# Multica on the platform: the runtime connector

[Multica](https://github.com/multica-ai/multica) is a task board where coding agents work issues
as teammates. Its agents run on *runtimes*: processes that claim the board's tasks and run them.
A `RuntimeConnector` makes the platform one. Each task Multica hands it runs as a turn of a
`ManagedAgent`:

- in the agent's sandbox;
- through the gateway;
- under the platform's guardrails, approvals and metering.

The answer, the steps and the token usage go back to the issue.

> **Not offered to third parties yet.** The connector is written clean-room from our own
> protocol record. Counsel reviews it before anyone outside the maintainers uses it. See
> [multica.md](../ecosystem/multica.md).

## How it works

```mermaid
sequenceDiagram
  participant M as Multica server
  participant C as connector (cmd/connector)
  participant G as gateway
  participant A as agent sandbox
  C->>M: register runtimes, heartbeat every 15 s
  C->>M: claim (every 5 s)
  M-->>C: task (issue, agent instructions, task token)
  C->>M: start, read the issue (task token), session
  C->>G: SendMessage (returnImmediately), contextId multica-<issue>
  G->>A: the turn, in the issue's session
  C->>G: SubscribeToTask
  G-->>C: steps, answer text, end
  C->>M: progress (steps), messages (text), complete or fail
  C->>M: usage (from the session's metering)
```

- **One conversation per issue.** A task's turn runs in `contextId` `multica-<issue id>`. Every
  task on the same issue continues that conversation, and with `sandbox.scope: session`, the same
  sandbox and workspace too.
- **The prompt** is the Multica agent's instructions, then the issue's identifier, title and
  description. The description is read with the task's own token.
- **Steps** become `progress` entries, such as "Calling: run_tests". The answer becomes
  `messages` and the task's output.
- **Cancel.** A cancel in Multica cancels the platform turn, and the connector acknowledges it.
- **Failures** are reported to Multica as a failed task, with the turn's reason:
  - a failed turn, for example one past `spec.harness.turnTimeoutSeconds`;
  - a lost stream;
  - a connector that stopped mid-task. Its turn is cancelled too, so nothing keeps running
    unreported.
- **Usage.** The session's metered tokens since the task began go back to the task as one usage
  row (provider `agentidp`, the agent's model). They are sent once the metering settles, a minute
  or two after the task ends.
- **Identity.** The connector calls agents with its own projected ServiceAccount token, so the
  sessions it opens answer to it alone. It can read sessions in its namespace and write its own
  RuntimeConnector's status, nothing else.
- **Network.** Its NetworkPolicy allows DNS, the gateway, the API server and the Multica
  server's port, and nothing else. A NetworkPolicy can't name a host, so the last rule is a port,
  not an address.

## Set it up

1. Run the agent that should work the issues, preferably with one sandbox per issue:

   ```yaml
   apiVersion: platform.agentidp.io/v1beta1
   kind: ManagedAgent
   metadata: {name: coder, namespace: team-a}
   spec:
     harness: {type: ClaudeCode}
     sandbox: {enabled: true, scope: session, ttlSeconds: 1800}
     model: {backend: ExternalAPI, provider: anthropic, model: claude-sonnet-5-5, apiKeySecret: anthropic-key}
   ```

2. Create a personal access token in Multica (Settings → API Tokens) for a member of the
   workspace, and store it:

   ```bash
   kubectl -n team-a create secret generic multica-token --from-literal=token=<the mul_ token>
   ```

3. Create the connector. `workspaceID` is the workspace's id in Multica:

   ```yaml
   apiVersion: platform.agentidp.io/v1beta1
   kind: RuntimeConnector
   metadata: {name: board, namespace: team-a}
   spec:
     type: Multica
     endpoint: https://multica.example.com
     workspaceID: bd1eeaf5-8375-4845-b4ca-023af6204212
     credentialsSecretRef: multica-token
     concurrency: 4
     runtimes:
     - {name: "Agent-IDP coder", agentRef: coder}
   ```

4. Wait for it:

   ```bash
   kubectl -n team-a get runtimeconnector board
   ```

   `Ready` means the connector runs. `Registered` means Multica accepted its runtimes, whose
   ids are in `status.runtimes`.

5. In Multica, create an agent on the **Agent-IDP coder** runtime and assign it an issue.

The connector registers under the RuntimeConnector's uid. A restarted connector comes back as the
same runtimes, and a deleted and recreated one as new runtimes. Rotating the token in the Secret
restarts the connector.

## What it does not do (yet)

The connector advertises no Multica capability, so the server sends it nothing beyond the basic
task flow. It does not use:

- Multica's WebSocket wake-ups and RPC frames: it polls instead, which the server serves the same;
- mid-run follow-up comments (`task-supplement-v1`);
- Multica skills bundles;
- the workspace's repositories: an agent clones what it needs through its own egress policy;
- per-task MCP configuration: the agent's tools are its ToolBindings.

[`docs/roadmap/deferred.md`](../roadmap/deferred.md) records each one and what would start it.
The protocol record ([multica-runtime-protocol.md](../ecosystem/multica-runtime-protocol.md)) is
what the implementation follows. A behaviour it doesn't describe is observed first, then
recorded, then built.

## Testing

- **Unit tests:**
  - `pkg/connector/multica` against a fake server: the complete, cancel, fail and stop paths, and
    the claim's `dispatched_at` echoed on start;
  - `pkg/connector` against an a2a-go agent: steps, answer text, cancel, the gateway bearer.
- **envtest:** `internal/controller/runtimeconnector_controller_test.go` covers the render,
  readiness, a credential rotation, and status written by both the operator and the connector.
- **e2e:**
  - **M42** (fast lane) runs a connector against `images/mock-multica`, the test double written
    from the protocol record. It checks registration and heartbeats, a task run end to end in a
    session-scoped harness-chat agent, usage, cancel, and a credential found nowhere in a pod
    spec.
  - **M42b** (nightly) covers a connector stopped mid-task and a turn past its timeout.
- **Interop:** an internal run against a self-hosted Multica v0.7.0 (2026-10-24). It confirmed
  the complete path (start, issue read, session, progress, messages, complete, usage after
  complete) and the cancel path (status `cancelled`, then cancel-ack).
