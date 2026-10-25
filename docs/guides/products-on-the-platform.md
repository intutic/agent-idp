# Products on the platform

A product that runs agents for its users (a task board, a chat app, an agent framework's own
server) can use Agent-IDP as its backend: the platform runs the agents in sandboxes, holds the
model keys, enforces guardrails and meters usage, and the product talks to them. It needs three
things, all of which the platform has: the Kubernetes API to run agents, A2A through the gateway
(or the platform API's conversations, which go through it) to talk to them, and the sessions'
usage.

## 1. Run an agent: the Kubernetes API

A product creates `ManagedAgent` objects (and the `ToolBinding`s, `MemoryBinding`s and policies
that go with them) in the namespaces it is allowed to write, with a ServiceAccount whose RBAC
says so. The chart's `agentidp-editor` ClusterRole is the usual grant for one namespace:

```sh
kubectl -n team-a create rolebinding my-product-editor --clusterrole=agentidp-editor \
  --serviceaccount=products:my-product
```

Pick the harness for the work: a catalog class (`ClaudeCode`, `Codex`, `QwenCode`, `LangGraph`,
...), your own image (`Custom`, see [byo-harness.md](byo-harness.md)), or an agent you run
yourself (`External`, [external-agents.md](external-agents.md)). For one conversation per sandbox,
set `sandbox.scope: session`.

## 2. Talk to it: A2A through the gateway

Every agent answers A2A JSON-RPC (v1.0 and v0.3) at its gateway address, `status.endpoint`:
`http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/<namespace>/<agent>/`. The gateway
requires a JWT, removes it before the agent, and records the verified caller on the conversation,
which then answers to no one else:

- a workload in the cluster sends a projected ServiceAccount token for the gateway's audience
  (`agentidp-gateway`): a `serviceAccountToken` volume, or `kubectl create token <sa> --audience agentidp-gateway`;
- a person sends an ID token from the chart's Dex or another configured issuer
  (`agentgateway.inboundAuth.providers`).

A conversation is a `contextId`: send it on every message, and each turn continues the same
session (and, with `scope: session`, the same sandbox). Turns are tasks (Agent Runtime Contract
0.3, §3a):

- send without waiting (`configuration.returnImmediately: true`; v0.3 `blocking: false`) and you
  get the task back at once;
- follow it with `SendStreamingMessage` or `SubscribeToTask`, which streams the task, then each
  step (the agent's thinking, its tool calls and their results, numbered by `agentidp.seq`), then
  its end; or poll `GetTask`;
- stop it with `CancelTask`;
- a task that is `input-required`, its status naming an `ApprovalRequest` (`agentidp.approval`),
  waits on a person's approval; an approver decides it, through the console or the platform API, or
  by sending its verdict on the task;
- have its updates pushed to a webhook (`tasks/pushNotificationConfig/set`, or
  `configuration.pushNotificationConfig` on the send).

A running task keeps its session alive past its idle TTL, watched or not. The platform API offers
the same as conversations (`CreateSession`, `SendMessage`, `GetTask`, `CancelTask`, `EndSession`,
`GetSessionUsage`): see [async-tasks-and-approvals.md](async-tasks-and-approvals.md).

## 3. Read what happened: sessions and usage

Each conversation is an `AgentSession` in the agent's namespace, named for the agent and the
`contextId` (`spec.contextId`). Its `status.usage` has the session's tokens in and out, its
estimated spend, its sandbox seconds and its A2A calls. Read it with the Kubernetes API, or from the
platform API (`ListSessions`, REST `/api/v1/sessions`, gRPC `PlatformService`), which serves the
same data under the caller's own RBAC. Usage reaches the session from the metering pipeline within
a minute or two of the calls.

## Examples

- **Multica**: the runtime connector ([multica-runtime.md](multica-runtime.md)) is a product of
  exactly this shape: it claims Multica's tasks, runs each as a turn of a session-scoped agent over
  A2A, relays the task's steps back, and reports its session's usage.
- **TrueForge**: run as a harness ([trueforge.md](trueforge.md)), it is an agent on the platform;
  as a product of its own, it can also use the platform's sandboxes for its code execution.
