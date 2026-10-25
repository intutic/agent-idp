# Async tasks, approvals and push notifications

Every turn an agent takes on Agent-IDP is an A2A task (Agent Runtime Contract 0.3, §3a). This
guide is for the client side: how to start a turn without waiting, follow it, stop it, approve
what it waits on, and have its updates pushed to you. Everything here goes through the shared
Gateway at `/a2a/<namespace>/<agent>/`, with a caller's JWT (a projected ServiceAccount token for
the gateway's audience, or an OIDC token): see [external-agents.md](external-agents.md) for the
gateway itself. The platform API offers the same over gRPC and REST (below).

## Start a turn and leave

Ask not to wait (v0.3 `configuration.blocking: false`, v1.0 `configuration.returnImmediately:
true`). The answer is the task at once; its id is scoped to your conversation (`agentidp:...`):

```json
{"jsonrpc":"2.0","id":"1","method":"message/send","params":{
  "configuration":{"blocking":false},
  "message":{"kind":"message","role":"user","messageId":"m1","contextId":"ticket-42",
             "parts":[{"kind":"text","text":"Fix the failing test"}]}}}
```

Then, at your pace:

- `tasks/get` (`GetTask`) answers its state: `submitted`, `working`, `input-required`, then
  `completed`, `failed` or `canceled`. A completed task's answer is its `reply` artifact.
- `tasks/resubscribe` (`SubscribeToTask`) streams it: the task as it stands, then every step
  (`agentidp.event`: `thinking`, `tool-use`, `tool-result`, `status`, numbered by `agentidp.seq`),
  through any wait for input, to its end. A stream that broke is followed again the same way.
- `tasks/cancel` (`CancelTask`) ends it `canceled` and stops what it started.

No turn is capped by the harness. `spec.harness.turnTimeoutSeconds` on the agent is the
platform's bound (`AGENTIDP_TURN_TIMEOUT_SECONDS`); a turn past it ends `failed`, saying so.

**A task keeps its sandbox.** A session-scoped agent's sandbox goes after
`spec.sandbox.ttlSeconds` idle. While a task runs it is never idle, even with no one watching.
The gateway notices every task it routes, keeps the running ones on the AgentSession
(`status.activeTasks`, the `platform.agentidp.io/active-tasks` annotation), and checks each about
once a minute until it ends.

## Approvals inside a task

A guardrail whose action is `approve` (a GuardrailPolicy, with an ApprovalPolicy that matches it)
holds a model call until a person decides. Inside a task:

- **The task waits for input.** It is `input-required`, and its status message names the
  ApprovalRequest: `{"agentidp.approval": {"namespace", "name", "rule", "reason", "expiresAt"}}`.
  The pending ones are also in the task's metadata, `agentidp.approvals`. A stream that started the
  turn ends there, as A2A streams do; resubscribe to follow the task through the wait.
- **The hold lasts** until the request is decided or expires (its ApprovalPolicy's `ttlSeconds`).
  A streamed model call is kept alive while it waits (SSE comments every 15 s, ARC-18), so a client
  that drops a silent connection holds on.
- **Deciding it.** An approver decides through the console, the platform API (`DecideApproval`,
  `POST /api/v1/approvals/<ns>/<name>/decision`), or on the task itself. Send a message on the task
  with a data part:

  ```json
  {"jsonrpc":"2.0","id":"2","method":"message/send","params":{"message":{
    "kind":"message","role":"user","messageId":"v1","taskId":"agentidp:...","contextId":"ticket-42",
    "parts":[{"kind":"data","data":{"agentidp.approval":
      {"namespace":"team-a","name":"<request>","verdict":"approve","comment":"looks fine"}}}]}}}
  ```

  The gateway records it as the caller's own decision when Kubernetes lets the caller update
  `approvalrequests/status` in that namespace (the `agentidp-approver` role). Through the gateway
  that means a ServiceAccount of the cluster; a person sends the same data through the platform
  API's `SendMessage`, as themselves. The answer is the task, still `input-required` until the
  request is decided; then the held call goes through (or the task fails, denied), and the task
  goes on.

A harness on the Go SDK keeps such a task `working` and reports the hold as a step: a2a-go ends
a task's execution at `input-required`. Its HarnessClass leaves `capabilities.inputRequired` off;
every arc-shim class has it.

**A harness can ask, too.** TrueForge's own tool approvals (`TRUEFORGE_REQUIRE_APPROVAL` on its
class: `@write`, `@destructive`, tool names) put the task in `input-required` with the question in
`agentidp.input` (the tool calls it wants to make). Answer on the task with
`{"agentidp.input": {"verdict": "approve" | "deny", "reason"}}`.

## Push notifications

Instead of following a task, have its updates delivered:

```json
{"jsonrpc":"2.0","id":"3","method":"tasks/pushNotificationConfig/set","params":{
  "taskId":"agentidp:...",
  "pushNotificationConfig":{"id":"ci","url":"https://hooks.example.com/agent","token":"verify-me",
    "authentication":{"schemes":["Bearer"],"credentials":"<receiver's own token>"}}}}
```

or inline on the send (`configuration.pushNotificationConfig`). v1.0's
`CreateTaskPushNotificationConfig`, `Get...`, `List...` and `Delete...` work the same.

- The gateway follows the task and POSTs every event to the URL: the task, each status and
  artifact update, through the end. Each carries the config's token (`A2A-Notification-Token` and
  `X-A2A-Notification-Token`) and, with `authentication`, an `Authorization` header.
- A callback is https on the public internet. One on a private or cluster address is refused
  unless the operator allows its network (`agentgateway.extProc.pushNotifications.allowCIDRs`),
  which may then be http.
- The configs, with the receivers' credentials, are kept in a Secret the conversation (or agent)
  owns, and go with it. One replica of the ext-proc delivers (a Lease); after a restart it picks
  every task with callbacks up again, replaying the task as it stands first.
- An agent's card says `capabilities.pushNotifications: true`.

## The platform API

For a product that drives agents (`internal/apiserver`; gRPC, gRPC-Web, Connect and REST on the
same port, with the same TokenReview and impersonation as the rest of the API):

| Call | REST | |
|---|---|---|
| `CreateSession` | `POST /api/v1/sessions` `{namespace, agent, contextId}` | needs `create` on agentsessions; owned by the caller |
| `SendMessage` | `POST /api/v1/sessions/<ns>/<name>/messages` `{text, taskId, data}` | streams `TaskEvent`s (SSE) |
| `GetTask`, `CancelTask` | `GET .../tasks/<task>`, `POST .../tasks/<task>/cancel` | |
| `EndSession` | `POST .../end` | its owner, or a caller who may `delete` agentsessions |
| `GetSessionUsage` | `GET .../usage` | tokens, cost, sandbox seconds, A2A calls, the agent's model |

Every turn goes through the gateway with the caller's own token, so its guardrails, metering and
conversation ownership apply as they do to any client. Send a ServiceAccount token for the
gateway's audience (`kubectl create token <sa> --audience agentidp-gateway`); the API accepts
it too. A `SendMessage` whose `data` carries `agentidp.approval` decides that approval as the
caller (`DecideApproval`'s path) and answers the task.

## Tests

ARC-14 to ARC-18 in the conformance checker (every catalog image, locally and in CI); M38 (async
tasks, cancel, resubscribe, the turn timeout, an unattended task outliving the idle window, and
M38b's twenty-minute turn); M39 (approvals as `input-required`, a verdict on the task); M41 (the
write API); M46 (push notifications for session- and agent-scoped agents).
