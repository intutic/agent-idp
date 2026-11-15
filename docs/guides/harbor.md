# Harbor evaluations in platform sandboxes

[Harbor](https://www.harborframework.com) (the Terminal-Bench team's agent-evaluation framework,
Apache-2.0) runs agents on tasks in sandboxes and scores them. Its sandbox back-ends are plug-ins,
and the platform ships one: each trial runs in a sandbox of a `SandboxService` of the **Native**
flavor, under the runtime, network policy and limits the service sets, metered like any other
sandbox ([provider-hub.md](../roadmap/provider-hub.md), part 2, slice 15).

## The pieces

- **A Native `SandboxService`** serves the platform's sandbox API (`/v1/sandboxes`): a caller
  creates a sandbox from an image, runs commands, moves files both ways and deletes it. See
  [Native sandbox services](#native-sandbox-services) below.
- **`agentidp_harbor:AgentIDPEnvironment`** (`sdk/python/agentidp-harbor`), Harbor's environment
  plug-in: `start` creates a sandbox from the task's `docker_image`, `exec` and the file calls go
  through the API, `stop` deletes it.
- **`ghcr.io/intutic/harbor-runner`** (`images/harbor-runner`): Harbor at `HARBOR_VERSION` with the
  plug-in, and two example tasks under `/opt/agentidp-harbor/tasks`. It runs
  `harbor run -e agentidp_harbor:AgentIDPEnvironment` with your arguments and ends with a one-line
  JSON summary (trials, errors, mean reward and its standard error), also its pod's termination
  message.

## Run an evaluation

The runner is a Job in the tenant's own namespace, under a ServiceAccount the service lists in
`auth.serviceAccounts`. It is not an Argo pipeline: pipelines of every tenant share one namespace
and one ServiceAccount, so a token from there would reach every tenant's sandbox service.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: {name: harbor, namespace: team-a}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: evals, namespace: team-a}
spec:
  flavor: Native
  native:
    images: ["docker.io/alexgshaw/"]   # Terminal-Bench 2.0's task images
    user: Root                         # task images install packages
    egress: Internet                   # and download them
  callers: [team-a]
  auth: {serviceAccounts: [{namespace: team-a, name: harbor}]}
  maxSandboxes: 8
  tenantRef: team-a
---
apiVersion: batch/v1
kind: Job
metadata: {name: terminal-bench, namespace: team-a}
spec:
  backoffLimit: 0
  template:
    spec:
      serviceAccountName: harbor
      automountServiceAccountToken: false
      restartPolicy: Never
      containers:
      - name: harbor
        image: ghcr.io/intutic/harbor-runner:<tag>
        args: ["-d", "terminal-bench@2.0", "-a", "oracle", "-n", "4"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: http://evals-sandbox-server.team-a.svc.cluster.local}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        volumeMounts: [{name: token, mountPath: /var/run/agentidp}]
      volumes:
      - name: token
        projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}
```

`kubectl get pod -l job-name=terminal-bench -o jsonpath='{.items[0].status.containerStatuses[0].state.terminated.message}'`
then prints the summary. The trials' directories (trajectories, verifier output) are under
`/work/jobs` in the runner's pod; mount a volume there to keep them.

- **Tasks must name a prebuilt `docker_image`**: the plug-in never builds. Terminal-Bench 2.0's
  tasks do (checked on one of its 89 tasks: `docker_image = "alexgshaw/<task>:<date>"`).
- **The runner needs internet egress** to fetch a dataset by name from Harbor's registry; a
  dataset already in the image or a volume (`-p <path>`) needs none.
- **Model calls.** An agent that calls a model reads its base URL and key from the runner's
  environment (`--ae`, `--base-url`); point it at the platform's gateway with a key that carries a
  budget. Agents that honour a base URL are listed in Harbor's docs; the `oracle` agent calls none.
- **Runtime and isolation** are the service's: its default `runtime` (gVisor), or a `className`
  naming an agent-sandbox class (Kata, say). `native.user: Root` runs only on a sandboxed runtime.
- **Users.** Commands run as the sandbox's user. With `native.user: Root`, a trial whose agent or
  verifier runs as another user gets `su` to it, as Harbor's Kubernetes environment does.

## Native sandbox services

`spec.flavor: Native` with a `native` block:

| Field | Meaning |
|---|---|
| `images` | Image prefixes a caller may start a sandbox from, matched on the full name (`python:3.12` is `docker.io/library/python:3.12`). `spec.image` is always allowed and is the default. |
| `user` | `NonRoot` (default) or `Root`: user 0 with the runtime's default capabilities, never privileged. Refused on a runtime that shares the host kernel (`runc`, a `HostKernel` class) and where the cluster assigns user IDs (OpenShift). |
| `egress` | `None` (default: DNS and `egressCIDRs` only) or `Internet` (everything but private and link-local addresses). |
| `gateway` | `true` admits the sandboxes to the platform's gateway, where an agent running inside one calls the model router with a key. `egressCIDRs` cannot do this on CNIs that apply CIDR rules to external addresses only (Cilium). |

`auth` is required. The API, under the service's URL:

| Call | Body | Answer |
|---|---|---|
| `POST /v1/sandboxes` | `{image?, env?, ttlSeconds?}` | `201 {id}`; `403` for an image outside `images`; `429` at `maxSandboxes` |
| `GET /v1/sandboxes/{id}` | | `{id, image, ready}` |
| `DELETE /v1/sandboxes/{id}` | | `204` |
| `POST /v1/sandboxes/{id}/exec` | `{command, cwd?, env?, timeoutSeconds?}` | `{exitCode, stdout, stderr, truncated}`; the first call waits for the sandbox to start |
| `PUT /v1/sandboxes/{id}/files?path=` | the file | `204` |
| `GET /v1/sandboxes/{id}/files?path=` | | the file |

Each sandbox is an agent-sandbox `Sandbox` of its own, made from the service's template with the
caller's image and deleted after `ttlSeconds` (default `idleTTLSeconds`, at most 24 hours) without
a call. `status.activeSandboxes` counts them and each running one is metered as `sandbox_seconds`
to the service's tenant, as a TrueForge service's are.

Not yet: Native on an Agent Substrate class (its actors come from one immutable template per image,
and the relay carries only the daemon's two POST calls); the service reports `Invalid` there.
Harbor's compose tasks (several containers per task) need a Docker daemon and are not supported.

## Evaluate a ManagedAgent (Replay)

Set `AGENTIDP_REPLAY_AGENT` to a ManagedAgent's name in the runner's namespace, and leave out
`-a`/`-m`: the runner evaluates that agent. It works for agents whose harness wraps a coding CLI
that Harbor installs:

| Harness type | Harbor agent | API on the gateway |
|---|---|---|
| ClaudeCode | `claude-code` | Anthropic Messages |
| Codex, Aider, Goose, OpenCode, OpenHands, QwenCode, Pi | `codex`, `aider`, `goose`, `opencode`, `openhands`, `qwen-coder`, `pi` | OpenAI |

Only `claude-code` is checked end to end (M60b); the others are mapped by name and rely on
Harbor's handling of `OPENAI_BASE_URL`. Any other harness type is refused by name.

What runs in each trial's sandbox:

- **The CLI**, installed by Harbor (`apt-get`, then the vendor's installer): the service needs
  `native.user: Root`, `native.egress: Internet`, and memory for the install (M60b gives each
  sandbox 3 GiB; Claude Code installs in about a minute under gVisor).
- **The agent's model**, through the gateway (`native.gateway: true`) on a key minted for the run:
  the runner creates a run identity, an External ManagedAgent named `<agent>-replay-<hex>` with
  the agent's `spec.model` and `guardrails.costCeilingUSD` set to `AGENTIDP_REPLAY_BUDGET_USD`
  (default 5), reads its key from `status.modelAccess`, and deletes it when the run ends, which
  revokes the key. Spend is metered to that identity, under the agent's tenant.
- **The agent's `harness.systemMessage`**, put before each task's instruction (Harbor's
  `prompt_template_path`).
- **Its tools that have an MCP URL**, with the bound Secret's token as `Authorization`. The
  sandbox must reach them: a URL on the internet does with `egress: Internet`; a Service in the
  cluster needs a NetworkPolicy of yours. UTCP tools and tools without a URL are left out and
  listed in the summary's `replay.notes`.

What does not run: the agent's harness container, its guardian, guardrails, approvals and memory.
A Replay score measures the CLI, the model and the instructions, not what the platform wraps
around them; the summary says so (`replay.notExercised`).

The runner's ServiceAccount needs, in its namespace: `agentidp-editor` (it reads the agent and its
ToolBindings and creates and deletes the run identity) and `get` on Secrets (the run key and tool
credentials). M60b (`test/e2e/m60b_harbor_replay_test.go`) is a complete example, with the task
mounted from a ConfigMap.

## Harbor without the plug-in

Harbor's own Kubernetes environment (`-e ack`) runs trials as bare pods through `pods/exec` in a
namespace you give it RBAC for. It needs no platform code, and gets none of the platform's sandbox
runtime, limits or metering.
