# Multica runtime protocol, as observed

This is the protocol a runtime speaks to a Multica server, recorded on the wire for the clean-room
rules in [multica.md](multica.md): the implementation (`pkg/connector/multica`) and its test double
(`images/mock-multica`) are written from this document only.

**How it was recorded.** 2026-10-24, internal testing only: Multica v0.7.0's published images
(`ghcr.io/multica-ai/multica-backend:v0.7.0`, `multica-web:v0.7.0`) self-hosted on one machine with
telemetry off (`DO_NOT_TRACK=1`), and Multica's own CLI daemon (`multica-cli-0.7.0-linux-arm64`,
checksum checked against the release) running one agent CLI. A logging reverse proxy of our own
stood between the daemon (and the web app) and the server and recorded every HTTP exchange and
WebSocket frame. Tasks were driven from the web app and the CLI: one completed, one cancelled while
running, one failed when its agent process died. Only what the record shows is here; a field the
record never carried is not described, and the connector does not use it.

## Identity and authentication

- Every request carries `Authorization: Bearer <token>`. The daemon used the user's personal access
  token (`mul_...`, created in Settings → API Tokens). The server answers `401` with
  `{"error": ...}` to a token it does not accept.
- The daemon also sent `X-Client-Platform: daemon`, `X-Client-Version` and
  `X-Client-Capabilities` (a comma-separated list) headers. A client that sends none of them was
  served the same way (below, "HTTP only").
- A daemon names itself with a `daemon_id` (a UUID it keeps) and a `device_name`.
- Each claimed task carries its own `auth_token` (`mat_...`), valid while the task runs and refused
  (`401`) once it has ended. With it the task's agent reads its issue (below).

## Registering

`POST /api/daemon/register`

```json
{"workspace_id": "<workspace>", "daemon_id": "<uuid>", "device_name": "observer", "cli_version": "0.7.0",
 "launched_by": "", "legacy_daemon_ids": [], "failed_profiles": null,
 "runtimes": [{"name": "Codex (observer)", "type": "codex", "version": "codex-cli 0.164.0", "status": "online"}]}
```

`200`: the workspace's repositories (`repos`, `repos_version`) and the registered runtimes, each with
the `id` every later call uses (`runtimes[].id`), `provider` (the type), `runtime_mode` (`local` for
this daemon), `status`, `visibility` and capability `metadata`. A runtime appears in the web app's
agent creation once registered; an agent is created on one runtime.

Before registering, the daemon read `GET /api/daemon/workspaces` and
`GET /api/daemon/workspaces/<workspace>/runtime-profiles`; after it, it called
`POST /api/daemon/runtimes/<runtime>/recover-orphans` (`{"orphaned": 0, "retried": 0}`) and read
`GET /api/daemon/workspaces/<workspace>/repos`. None of these is needed to run tasks.

## Staying connected

- **WebSocket** `GET /api/daemon/ws?runtime_ids=<runtime>[,<runtime>...]` (bearer as above). Frames
  are JSON text, `{"type": ..., "payload": {...}}`.
  - The daemon sends `daemon:heartbeat` every 15 seconds,
    `{"runtime_id": "<runtime>", "supports_batch_import": true}`, and the server answers
    `daemon:heartbeat_ack`, `{"runtime_id": ..., "status": "ok", "server_capabilities": ["rpc-v1"]}`.
  - The server sends `daemon:task_available`, `{"runtime_id": ..., "task_id": ...}` (`task_id` may be
    absent), when there is work to claim.
  - The server also sends task status frames (`"status": "queued" | "running" | "cancelled"`, with
    `task_id`, `issue_id`, `agent_id`) and `task:progress` frames; a runtime needs none of them.
  - With `rpc-v1`, the daemon sends HTTP calls as frames: `daemon:rpc_request`,
    `{"request_id": "<uuid>", "method": "tasks.claim", "body": {...}, "timeout_ms": 5000}`, answered by
    `daemon:rpc_response`, `{"request_id": ..., "status": 200, "body": {...}}`.
- **HTTP heartbeat** `POST /api/daemon/heartbeat`, the same body as the frame's payload, answered
  `{"status": "ok"}` (and `pending_model_list` when the server wants the runtime's model list: an
  optional exchange the connector does not take part in).

## Claiming

`POST /api/daemon/tasks/claim` (or the `tasks.claim` RPC frame), on a `task_available` push and on a
poll:

```json
{"daemon_id": "<uuid>", "max_tasks": 20, "runtime_ids": ["<runtime>"]}
```

answers `{"claim_poll_hint_supported": true, "tasks": [...]}` (`{"tasks": [...]}` over plain HTTP from a
client that sent no capabilities). A claimed task (fields the connector reads):

| Field | Meaning |
|---|---|
| `id` | the task (a "run" in the web app) |
| `runtime_id`, `workspace_id`, `workspace_slug` | where it runs |
| `issue_id`, `issue_identifier` (`OBSE-2`), `thread_name` (the issue's title) | the work |
| `agent` | `{"id", "name", "instructions", "skill_refs": [...]}` |
| `auth_token` | the task's own token (`mat_...`) |
| `attempt`, `max_attempts` | its retry count |
| `status` | `dispatched` when claimed |
| `dispatched_at` | when it was claimed (RFC 3339, microseconds) |

## Running a task

All under `/api/daemon/tasks/<task>/`, in the order the daemon used them:

| Call | Body | Answer |
|---|---|---|
| `POST start` | `{"runtime_id", "dispatched_at", "capabilities": [...]}`: `dispatched_at` the claimed task's own, verbatim | the task; `409` `{"error": "task claim is stale or task is no longer startable"}` for any other `dispatched_at` |
| `POST progress` | `{"step": 1, "summary": "Launching codex", "total": 2}` | `{"status": "ok"}` |
| `POST messages` | `{"messages": [{"seq": 1, "type": "text", "content": "...", "created_at": "<RFC 3339>"}]}` | `{"status": "ok"}` |
| `POST session` | `{"session_id", "work_dir"}` | `204` |
| `GET status` (every 5 s) | | `{"status": "running" \| "cancelled"}` |
| `POST usage` | `{"usage": [{"provider", "model", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"}]}` | `{"status": "ok"}` |
| `POST complete` | `{"output": "<the agent's answer>", "workspace_id", "completion_path"}` | the task |
| `POST fail` | `{"error": "codex process exited", "failure_reason": "agent_error.process_failure", "session_id", "work_dir"}` | the task |
| `POST cancel-ack` | | `{"status": "ok"}` |

- `seq` numbers a task's messages from 1. The only message `type` the record carries is `text`.
- **Cancel.** A cancel (`POST /api/tasks/<task>/cancel`, from the web app or CLI) shows on the
  task's next `GET status` as `cancelled`; the runtime stops the agent and answers
  `POST cancel-ack`, and sends neither `complete` nor `fail`.
- The daemon also polled `POST supplements/claim` every 5 seconds while a task ran (capability
  `task-supplement-v1`, follow-up comments delivered mid-run; empty answers in the record) and
  resolved the agent's skills (`POST /api/daemon/runtimes/<runtime>/tasks/<task>/...`). The connector
  advertises no capability and does neither.

## Reading the issue

The claimed task names the issue but does not carry its description. The task's agent reads it:
`GET /api/issues/<issue>` with `Authorization: Bearer <task auth_token>` answers the issue,
including `title`, `description`, `identifier`, `status`, `priority` and `labels`.

## HTTP only

A second, separate run registered a runtime of type `agentidp` from a plain HTTP client (none of the
daemon's headers, no WebSocket) and found:

- the server accepted the type: `provider` came back `agentidp`, `runtime_mode` `local`;
- `POST /api/daemon/heartbeat` every 15 seconds kept the runtime `online`, its `last_seen_at`
  moving about every 30 seconds;
- `POST /api/daemon/tasks/claim` answered `{"tasks": []}` with nothing queued;
- a runtime that stopped heartbeating still showed `online` 150 seconds later: the server's offline
  sweep is slower than that;
- the record has no call that unregisters a runtime. Registering again under the same `daemon_id`
  and runtime name is how a daemon comes back.

## The second run: what a claimed task carries

2026-10-25, internal testing only: the same published images, self-hosted again with telemetry
off, against a test account; no Multica CLI. A plain HTTP client of ours registered a runtime of
type `agentidp` and claimed tasks itself, and the agent, its workspace and its issues were set up
through the server's HTTP API (`POST /api/agents?workspace_id=`, `PATCH /api/workspaces/<id>`,
`POST /api/issues?workspace_id=`, `POST /api/issues/<issue>/comments?workspace_id=`), every
exchange through the same logging proxy. An agent with a custom environment variable, a custom
argument and an MCP configuration, in a workspace with one repository, was given an issue; a
comment was posted while its task ran; then the agent was mentioned in a second comment.

**A task claimed without capabilities** (no `X-Client-Capabilities`, which is how the connector
claims) carries, besides the fields above:

| Field | Meaning |
|---|---|
| `agent.custom_env` | the agent's environment variables, `{"NAME": "value"}`, values in clear |
| `agent.custom_args` | the agent's extra command-line arguments, `["--flag"]` |
| `agent.mcp_config` | `{"mcpServers": {"<name>": {"type": "http", "url", "headers": {...}}}}` |
| `agent.skills` | `[{"id", "name", "content", "files": [{"path", "content"}]}]`: each skill's `SKILL.md` (front matter `name`, `description`) and its supporting files. The server adds its own (`multica-platform`; `multica-working-on-issues` on a comment's task) |
| `repos` | the workspace's repositories, `[{"url", "description"}]` |
| `kind` | `direct` (an assignment) or `comment` |
| `trigger_comment_id`, `trigger_comment_content`, `trigger_summary`, `trigger_author_name`, `trigger_author_type`, `trigger_thread_id` | on a `comment` task: the comment it answers |
| `delivered_comment_ids` | the comments the task delivers |

A client that announces `skill-bundles-v1` gets `agent.skill_refs` instead of `agent.skills`
(`{"id", "source", "name", "hash", "size_bytes", "file_count", "files": [{"path", "sha256"}]}`,
the content fetched elsewhere); the connector announces nothing and reads `skills`.

**Follow-ups.** A comment posted while a task ran was not delivered through `supplements/claim`
(empty answers, with `task-supplement-v1` on `start`). Once the task completed, the comment
became the issue's next task, `kind: comment`, carrying it as above. No claimed task carried a
prior session: a later task on the same issue names the issue, and continuity is the runtime's.

**`start`** answers the task without the agent's fields; the claim is where they are.

**Two processes, one daemon id.** While one process ran a task it had claimed and started, a
second registered the same runtime under the same `daemon_id`: the server answered the same
runtime id, the first task stayed `running` (`GET status`) and completed normally, and the
second process's claim was handed a different task. Registering again does not take a runtime's
running tasks from the process that runs them.

## Connector use

The connector (`pkg/connector/multica`) speaks HTTP, and listens on the WebSocket for
`daemon:task_available` only. It registers its runtimes with the daemon's body shape, its
`daemon_id` the RuntimeConnector's own uid (so a restarted connector, or a second replica,
registers the same runtimes); heartbeats each runtime every 15 seconds; and claims on each wake
and every 5 seconds while it has room. It reads the claim's `kind`, `trigger_*` fields, `repos`
and the agent's `custom_env`, `mcp_config` and `skills` (above). It sends none of the daemon's `X-Client-*` headers
and advertises no capability (`"capabilities": []` on `start`), so the server offers it nothing it
does not do. For each task it calls `start`; reads the issue with the task's token; reports
`session`; runs the turn on the platform; reports `progress` for the turn's steps and `messages`
(`text`) for its answer; polls `status` every 5 seconds for a cancel, which it answers with
`cancel-ack`; and ends with `complete` or `fail`. Then, once the platform's metering of the turn
settles (a minute or two), it reports `usage`. It sends no field this record does not show.
