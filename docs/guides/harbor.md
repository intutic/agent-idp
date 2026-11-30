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

- **A task with a prebuilt `docker_image`** runs in a sandbox from that image. Terminal-Bench
  2.0's tasks name one (checked on one of its 89 tasks: `docker_image = "alexgshaw/<task>:<date>"`).
  A task with a `docker-compose.yaml`, or with only a Dockerfile, needs a Docker sandbox:
  [Compose tasks and image builds](#compose-tasks-and-image-builds).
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

Harbor's compose tasks (several containers per task) need a Docker daemon and are not supported.

### On an Agent Substrate class

A Native service whose `className` names a `substrate` class keeps each sandbox as an Agent
Substrate actor. What differs from pod sandboxes:

- **Images by digest.** Substrate runs only images pinned by digest, so `spec.image` must be one
  (`image@sha256:...`), and `POST /v1/sandboxes` with a tag answers `400` with
  `"reason": "DigestRequired"`. The Harbor plug-in then resolves the tag through the registry's API
  (anonymous pull tokens, as Docker Hub and GHCR serve them) and asks again; tasks keep naming
  tags. Name `native.images` prefixes without the tag (`docker.io/library/python`), so a pinned
  reference matches.
- **A template per image.** The server makes an ActorTemplate for each image (and `env`) a caller
  asks for, from the inputs of the service's own template; Substrate snapshots a template's first
  actor, so the first sandbox from a new image takes longer. The operator deletes a template no
  actor uses.
- **User.** An actor runs its image's user. `native.user: Root` keeps it; `NonRoot` (the default)
  has the exec daemon run every command, and own every uploaded file, as user 65532.
- **Egress** is by hostname, Substrate's model: `egress: Internet` allows every name over HTTP on
  any port, and over TLS on 443, passed through and not intercepted, and `native.gateway` allows
  the gateway's name. HTTPS to a bare IP address, or on a port other than 443, is not let out:
  Substrate matches TLS by its SNI, and refuses an HTTP and a TLS rule for every name that both
  cover all ports, which the platform sent until the conformance suite found it (Substrate 1.0.0,
  2026-11-15). `egressCIDRs` and `codeMode` remain refused on Substrate classes.
- **TTL.** Each sandbox's TTL is kept in its actor's name, so a restarted server keeps it. An idle
  actor is suspended after a quarter of it (at most five minutes) and resumed by its next call.
- Downloads go through the operator's relay, which carries the daemon's `GET /files` too.

## Compose tasks and image builds

A task whose environment is a `docker-compose.yaml` (a main service beside a database, say), or a
Dockerfile with no `docker_image`, runs in one **Docker sandbox**: a VM whose container is
privileged inside it and runs a Docker daemon of its own. The plug-in starts the daemon, builds
the task's images and starts its services there with Harbor's own compose files (as Harbor's GKE
environment does in a privileged pod), and runs the trial's commands and file transfers in the
`main` service. The service allows it with `native.docker`:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: kata}
spec: {provider: agent-sandbox, isolation: Sandboxed, agentSandbox: {runtimeClassName: kata-qemu-runtime-rs}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: docker, namespace: team-a}
spec:
  flavor: Native
  className: kata
  native:
    user: Root                               # the daemon runs as root
    egress: Internet                         # it pulls the services' images
    docker: true
    images: ["docker.io/library/docker:"]    # the Docker sandbox's own image
  resources: {limits: {cpu: "4", memory: 8Gi}}  # the whole compose stack lives in it
  auth: {serviceAccounts: [{namespace: team-a, name: harbor}]}
  tenantRef: team-a
```

- **Only on Kata.** A privileged container is contained only by a VM per pod, whose runtime hands
  it the guest's devices and none of the node's (`privileged_without_host_devices`, which
  kata-deploy and OpenShift sandboxed containers set). The service reports `Invalid` for
  `native.docker` under any RuntimeClass whose handler is not Kata's (gVisor, runc), without
  `native.user: Root`, or on a Substrate or external class. With the chart's Kyverno policies on,
  `kyverno.vmRuntimeClasses` lists the RuntimeClasses under which a privileged pod is admitted.
- **The image** is `docker:28.3.3-dind` unless the runner passes `--ek dind_image=<image>`; it must
  carry `dockerd-entrypoint.sh` and the compose plug-in.
- **Storage.** Under Kata's QEMU and Cloud Hypervisor shims the guest's root filesystem is
  virtio-fs, so the daemon stores images with the `vfs` driver: correct, slower and larger than
  overlay2. Give the service room (`resources`), or use Firecracker (`kata-fc`), whose block-device
  root filesystem takes overlay2.
- The runner image carries one compose task, `/opt/agentidp-harbor/compose-tasks/kv-ping` (main
  built from a Dockerfile, a Redis service beside it), which M60d runs with the oracle on the GCE
  KVM lane.

## Run evaluations from a PipelineBinding

A `PipelineBinding` can carry the run as `spec.eval`, and the operator renders the Job above for
each `EvalRun` of it: the sandbox service's URL and a token for it, the results store, the agent
under test, then your `env`. An `EvalRun` starts by hand, per event of the binding's Argo Events
source, or whenever the evaluated agent's spec changes:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineBinding
metadata: {name: nightly, namespace: team-a}
spec:
  workflowTemplates: {}
  trigger: argo-events
  events:
    calendar: {schedule: "0 3 * * *"}
    target: {eval: true}                 # each tick creates an EvalRun
  eval:
    sandboxServiceRef: evals             # Native, and its auth lists the ServiceAccount below
    serviceAccountName: harbor
    args: ["-d", "terminal-bench@2.0", "-n", "4"]
    agent: {name: coder, method: Replay, runOnChange: true}   # optional; or -a <agent> in args
    results:
      url: s3://models/evals
      endpoint: http://minio.agentidp-system.svc.cluster.local:9000
      credentialsSecretRef: object-store   # keys accessKeyId, secretAccessKey
    historyLimit: 10                     # finished runs kept
---
apiVersion: platform.agentidp.io/v1beta1
kind: EvalRun
metadata: {name: by-hand, namespace: team-a}
spec: {pipelineBindingRef: nightly}
```

```
$ kubectl -n team-a get evalruns
NAME      BINDING   PHASE       MEAN REWARD   AGE
by-hand   nightly   Succeeded   0.75          9m
```

- **Status.** `status.summary` holds the runner's summary (trials, rewarded, errors, mean reward
  and its standard error, where the results went); `status.agentGeneration` is the agent's
  generation the run evaluated. The Job keeps its logs until `historyLimit` prunes the run.
- **Pending runs say why.** A run waits, with the `Started` condition's reason, for the binding,
  a Native service whose `auth.serviceAccounts` lists the runner's ServiceAccount, the agent and
  the results Secret.
- **The runner image** is the chart's `evalRunner.image`; `spec.eval.image` overrides it.
- **Each Harbor job is named after its run** (`--job-name <run>`) unless `args` name one, so
  results land under `<url>/<namespace>/<run>/`.
- **Run on change** starts a run for each new generation of the agent once it is Ready, the first
  included; the binding records the generation in `status.evalAgentGeneration`.

## Results in the object store

With `AGENTIDP_RESULTS_URL` set to `s3://<bucket>/<prefix>`, the runner uploads each Harbor job's
directory (every trial's trajectory, verifier output and `result.json`) and the run's
`summary.json` to `<prefix>/<namespace>/<job name>/`, and lists where in the summary's `results`.
Name the job with Harbor's `--job-name`; its default is the start time. The store is any S3 API,
configured with the standard AWS variables:

```yaml
        env:
        - {name: AGENTIDP_RESULTS_URL, value: "s3://models/evals"}
        - {name: AWS_ENDPOINT_URL, value: "http://minio.agentidp-system.svc.cluster.local:9000"}  # not for AWS S3
        - {name: AWS_ACCESS_KEY_ID, valueFrom: {secretKeyRef: {name: object-store, key: accessKeyId}}}
        - {name: AWS_SECRET_ACCESS_KEY, valueFrom: {secretKeyRef: {name: object-store, key: secretAccessKey}}}
```

A failed upload fails the run (`uploadError` in the summary): the results would go with the pod.
The chart's development MinIO admits pods labelled `platform.agentidp.io/eval-runner: "true"`
from any namespace; give the runner's pod template that label, and credentials of its own (with
the chart's MinIO, a copy of `agentidp-object-store`; elsewhere, keys limited to the prefix).

## Harbor's own agents on the platform's models

Agents that call a model from the runner, such as `terminus-2`, take the gateway as their base URL
and a key minted for the run: an External ManagedAgent with the model and a budget, whose
`status.modelAccess` names the key's Secret and the router model.

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: terminus-run, namespace: team-a}
spec:
  harness: {type: External, external: {url: "https://terminus.invalid/"}}
  model: {backend: ExternalAPI, provider: openai, model: gpt-5}
  guardrails: {costCeilingUSD: "20"}     # the run's budget
```

Then run Harbor with `-a terminus-2 -m openai/<status.modelAccess.model> --base-url
<status.modelAccess.baseURL>` and `OPENAI_API_KEY` from that Secret's `api-key`; spend is metered to
the run identity, and deleting it revokes the key. Terminus installs tmux in each sandbox, so the
service needs `native.user: Root` and `egress: Internet`. M60's nightly spec runs it end to end
with mockllm.

## Evaluate a ManagedAgent (Replay)

Set `AGENTIDP_REPLAY_AGENT` to a ManagedAgent's name in the runner's namespace, and leave out
`-a`/`-m`: the runner evaluates that agent. It works for agents whose harness wraps a coding CLI
that Harbor installs:

| Harness type | Harbor agent | API on the gateway |
|---|---|---|
| ClaudeCode | `claude-code` | Anthropic Messages |
| Codex | `codex` | OpenAI Responses |
| Aider, Goose, QwenCode, Pi | `aider`, `goose`, `qwen-coder`, `pi` | OpenAI Chat Completions |
| OpenCode | `opencode` | its own OpenAI provider (Responses) |
| OpenHands | `openhands-sdk` (the SDK the platform's OpenHands harness runs; openhands-ai 1.x no longer ships the CLI Harbor's `openhands` drives) | OpenAI Chat Completions |

Each is checked end to end in M60b (Claude Code in the fast lane, the rest nightly). The runner
passes the gateway with Harbor's own `--base-url`, `--api-key-name` and `--api-format`, so each
agent gets them in its own variables; Claude Code and Goose append `/v1` themselves and are given
the base without it. Any other harness type is refused by name.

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

## Evaluate a ManagedAgent as it runs (Bridge)

Replay leaves out what the platform wraps around an agent. Bridge runs the agent itself: set
`AGENTIDP_BRIDGE_AGENT` to its name. For each trial the runner:

1. serves an MCP server on the runner pod's port 8765, whose tools act in the trial's sandbox:
   `shell` (a command, its exit code and output), `read_file` and `write_file`;
2. clones the agent (`<agent>-trial-<hex>`, without `placement`) with one more tool, `sandbox`,
   pointing at that server, and a ToolBinding whose Secret holds a token for this trial only;
3. once the clone is Ready and the binding Bound, sends the task's instruction to the clone over
   A2A through the gateway, and waits for its task to end;
4. deletes the clone, its ToolBinding and Secret; Harbor's verifier then checks the sandbox.

Everything the agent has on the platform runs: its harness, guardian, guardrails, approvals,
memory and model access. What it needs:

- **A harness that calls MCP tools:** its HarnessClass lists `mcp` in
  `capabilities.toolProtocols`. Others are refused by name.
- **A Service for the runner's MCP port**, named in `AGENTIDP_BRIDGE_SERVICE` as
  `<service>.<namespace>.svc.cluster.local`, in the agent's namespace (the sandboxed harness reaches
  Services there, as it reaches any bound tool).
- **A gateway token:** a projected ServiceAccount token with audience `agentidp-gateway` at
  `AGENTIDP_GATEWAY_TOKEN_FILE`.
- **RBAC in its namespace:** `agentidp-editor` (agents and ToolBindings) and `get`, `create` and
  `delete` on Secrets.
- **Quota:** each clone is an agent of the tenant, so trials run at most as many at once as
  `maxAgents` leaves room for. A clone takes about a minute to start (an AutoGen agent on kind).

A harness sends no conversation ID on its tool calls, which is why each trial gets a clone of its
own. M60b's Bridge spec (`test/e2e/m60b_harbor_replay_test.go`) is a complete example.

## Harbor without the plug-in

Harbor's own Kubernetes environment (`-e ack`) runs trials as bare pods through `pods/exec` in a
namespace you give it RBAC for. It needs no platform code, and gets none of the platform's sandbox
runtime, limits or metering.
