# Multica on the platform: the runtime connector

[Multica](https://github.com/multica-ai/multica) is a task board where coding agents work issues
as teammates. Its agents run on *runtimes*: processes that claim the board's tasks and run them.
A `RuntimeConnector` makes the platform one. Each task Multica hands it runs as a turn of a
`ManagedAgent`:

- in the agent's sandbox;
- through the gateway;
- under the platform's guardrails, approvals and metering.

The answer, the steps and the token usage go back to the issue.

> **Licensing.** The connector is written clean-room from our own protocol record and ships no
> Multica code. Connect your own Multica instance (self-hosted, or your Multica Cloud account);
> the platform never hosts one for you. Counsel's review and its conditions are in
> [multica.md](../ecosystem/multica.md#before-offering-it-to-third-parties).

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
  description (read with the task's own token), then a triggering comment, the agent's skills and
  the workspace's repositories (below).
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

## What a task brings

The connector announces no Multica capability, and claims tasks as a plain HTTP client. The server
hands such a client everything inline (recorded in
[multica-runtime-protocol.md](../ecosystem/multica-runtime-protocol.md#the-second-run-what-a-claimed-task-carries)),
and the connector passes it to the turn: in its prompt, and in a data part `agentidp.task` that
the harness applies before the turn (arc-shim; Agent Runtime Contract 0.3, §3a).

| From Multica | On the platform |
|---|---|
| the agent's skills | written to `.skills/<name>/` in the workspace (each `SKILL.md` and its files), and listed in the prompt |
| the workspace's repositories | listed in the prompt; cloned shallow into `repos/` through the agent's egress proxy when its image has git and the host is allowed |
| the agent's custom environment | set on the processes the turn starts (a coding CLI started for the conversation keeps the first turn's) |
| the agent's MCP config | with `spec.allowRemoteMCP`, its remote (http) servers become the turn's tools, headers included; local (stdio) servers are skipped. The guardian's egress allowlist still decides what the sandbox reaches |
| a comment on the issue | the issue's next task (`kind: comment`): the comment is in its prompt, and it continues the issue's conversation, so the agent has the earlier turns |
| a task to claim | the server's WebSocket wake claims at once; the 5-second poll catches anything a dropped connection missed |

Custom arguments (`custom_args`) are a CLI's flags on the user's own machine and are not applied.
A comment posted while a task runs is not delivered mid-run (Multica's `task-supplement-v1`
answered nothing in the record); it becomes the next task once the running one ends.

**Several replicas.** `spec.replicas` runs that many connector processes under one daemon id.
They register the same runtimes and claim independently: Multica hands each task to one claim,
and a re-registration leaves running tasks with the process that runs them.

**Admission.** A RuntimeConnector is refused when a runtime's agent cannot serve it: one sandbox
for every conversation (it needs `sandbox.scope: session`, or a kagent agent), or a HarnessClass
without `capabilities.asyncTasks`. An agent that doesn't exist yet is a warning.

The protocol record is what the implementation follows. A behaviour it doesn't describe is
observed first, then recorded, then built.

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
