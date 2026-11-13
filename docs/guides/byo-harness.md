# Bring your own harness

A harness is the process an agent runs: a container that takes each message, asks the agent's model
(and tools) what to do, and answers. Agent-IDP runs any container that speaks the
[Agent Runtime Contract](../spec/agent-runtime-contract.md) and gives it a sandbox, model access,
guardrails, tools, memory, metering and a gateway address. There are two ways to bring one:

| | `type: Custom` | A `HarnessClass` |
|---|---|---|
| Who it is for | one agent, or trying a harness out | a harness many agents run, offered to a whole cluster |
| Where the image is named | each agent's `spec.harness.image` | once, in the class; agents name the class as their `type` |
| Defaults (`command`, `args`, `env`) | the agent's own | the class's, which an agent can override |
| Capabilities checked at admission | no | yes: tools and workspace are checked against what the class says it does |

## 1. Write the harness

Your container must:

- serve A2A JSON-RPC on port **8080**, in v1.0 and v0.3 on the same `POST /`: `SendMessage` and `message/send`
  (and `SendStreamingMessage` and `message/stream` if its card says `capabilities.streaming: true`), and the agent
  card at `GET /.well-known/agent-card.json`;
- send every model call to `AGENTIDP_MODEL_BASE_URL`, asking for `AGENTIDP_MODEL_NAME`, and forward the
  `x-agentidp-session` header it receives on those calls;
- read its system prompt from `AGENTIDP_SYSTEM_MESSAGE` and its tools from `TOOL_<NAME>_URL`
  (`TOOL_<NAME>_TOKEN`, sent as a bearer; `TOOL_<NAME>_PROTOCOL`, `mcp` or `utcp`; `TOOL_<NAME>_TOOLS`, the
  tools the model may be offered), and call a bound tool when its model asks;
- run each turn as a task (contract 0.3, §3a): a send that asks not to wait answers the task at once, which
  `GetTask` reports on, `CancelTask` ends and `SubscribeToTask` replays; cap no turn itself, and fail one that runs
  past `AGENTIDP_TURN_TIMEOUT_SECONDS` when that is set;
- run as a numeric non-root `USER` (`USER 65532:65532`), with no capability and nothing to install at run time:
  sandboxes set `runAsNonRoot`, which the kubelet can verify only for a numeric user (contract §6, ARC-19).

It never receives a model credential: the base URL is a platform proxy that holds it.

For a Python framework, the quickest route is `images/arc-shim/arc_shim.py`: subclass `Adapter`, implement
`reply(prompt, history, session_id, context_id)`, and call `arc_shim.serve(...)`. The shim handles the card,
both JSON-RPC versions, the error codes, the session header, the tool clients and the tasks: every turn runs as
one, kept in the workspace when there is one. To let a client watch a turn, implement `reply_stream` instead,
yielding `arc_shim.TaskEvent`s: `text` for the answer, and `thinking`, `tool-use`, `tool-result`, `status` or `log`
for the steps on the way. Run a CLI with `arc_shim.run_cli`, not `subprocess`: the process belongs to the turn's
task, so cancelling the task, or the turn timeout, stops it and everything it started. A model call has no deadline
of its own either: the shim's `openai_chat` waits as long as the model takes, and a framework's model client takes
`arc_shim.model_timeout()` (the turn timeout, or a week), because model SDKs give up at ten minutes by default
(openai, litellm) or sooner (OpenHands five, TrueForge two) and retry, which ends a turn the contract lets run.
`ARC_LONG=11m make harness-conformance IMAGE=<ref>` proves it (ARC-16). `images/harness-langgraph/` is a worked
example; `images/harness-claudecode/` runs a CLI.

For Go, use the SDK in `sdk/go/arc` (module `github.com/intutic/agent-idp/sdk/go/arc`): give `arc.Agent` a `Reply`
function and call `arc.Serve`. It serves the card and both JSON-RPC versions, and A2A v1.0 gRPC when
`ARC_GRPC_PORT` is set. It keeps each conversation's history, and `Runtime.Chat` calls the model with the session
header and runs the bound tools the model asks for. Every non-blocking send and stream runs as a task: `Reply`'s
context ends when the task is cancelled or the turn times out, and `turn.Emit` reports a step as it happens.
`images/harness-echo/` is the example.

For TypeScript (Node 24), use the SDK in `sdk/ts/arc` (package `@intutic/arc`, on the A2A JS SDK): give `serve`
an `Agent` whose `reply(turn)` answers, and it serves the card and both JSON-RPC versions, keeps each
conversation's history (`turn.history`) and runs every non-blocking send and stream as a task kept in the
workspace. `turn.signal` aborts when the task is cancelled or the turn times out, and `turn.emit` reports a step.
`chat` calls the model with the session header and runs the bound tools; `modelFetch` is a fetch with no deadline
of its own, for a framework's model client (Node's fetch gives up on an answer that has not begun in five
minutes). For a framework on the Vercel AI SDK, `@intutic/arc/ai-sdk` gives the platform's model
(`platformModel`), the bound tools as AI SDK tools (`platformTools`), and a turn's stream as its steps
(`streamSteps`). `localMCPURL` serves every bound tool, MCP and UTCP alike, over MCP on localhost, and
`sessionModelURL` gives a conversation a model URL of its own that adds its session header, for a CLI or a
framework that keeps its model URL in a config file. `sdk/ts/arc/examples/chat.ts` is the example; the
`images/harness-ts-base` image has the SDK installed, for an image `FROM` it to add its framework and `main.ts`.
gRPC (ARC-13) is the Go SDK's alone.

Check the image before deploying it. This runs it next to a mock model and prints one line per requirement:

```sh
make harness-conformance IMAGE=ghcr.io/you/my-harness:1
```

### An existing agent CLI: pick its protocol family

Most coding agents already speak a protocol for driving them programmatically. `images/arc-shim` has one
adapter per protocol family, so a CLI of a family it knows needs no adapter of its own, only an image that
carries it:

| Family | Adapter | The CLI runs as | Catalog class |
|---|---|---|---|
| Agent Client Protocol (ACP) | `arc_acp.py` | `<cli> --acp` (or the CLI's own flag), one process per conversation | `QwenCode`, `OpenCode`, `Gemini`, `OpenClaw`, `Hermes`, `Grok`, `Copilot` |
| Codex app-server | `arc_codex.py` | `codex app-server`, one thread per conversation | `Codex` |
| Claude Code stream-json | `arc_claude.py` | `claude --input-format stream-json --output-format stream-json` | `ClaudeCode` |
| Pi RPC | `arc_pi.py` | `pi --mode rpc`, one process per conversation, its session resumed by id | `Pi` |

Each keeps the agent's process running between turns and resumes its session from the workspace after a
restart; streams the agent's steps (its thinking, tool calls and their results) to the task; cancels a turn
the agent's own way (`session/cancel`, `turn/interrupt`, an interrupt request) without stopping the agent;
and points the agent's model at the platform and its tools at the shim's localhost MCP server.
A CLI whose protocol mode cannot do that, or that has none, gets an adapter of its own, in its image's
`main.py`: `Cline` (print mode: its ACP mode ignores a custom endpoint, see
[cline-headless.md](../ecosystem/cline-headless.md)), `Continue` and `DSH` (one run per turn, each
resuming its own session), and `RooCode` (one process over Roo's stdin stream, its provider set by the
stream's `start` command). An agent whose session cannot outlive a restart keeps the conversation in
`arc_shim.Transcript`, a file in the workspace, and hands it to the agent when it starts again.

A harness that is a server of its own runs it on localhost and drives its API: `Agentico` (DoorDash's
Agentic Orchestrator, one `agentico server` per conversation, its supervisor's permission requests and
questions asked of the task's caller), `N8n` (an AI Agent workflow through its chat webhook) and
`OpenWebUI` (its chat completions, the bound tools as an MCP tool server). One whose model URL is set
once, in a credential or a connection, gets one from `arc_shim.session_model_url(rt, session, key=...)`
and moves it to each turn's session.

The ACP adapter takes any ACP agent from environment variables, so a new one is a `HarnessClass`, not code:
build an image `FROM ghcr.io/intutic/harness-acp-base` that also installs the agent (images/harness-qwencode
is one), and set in the class's `defaults.env`:

| Variable | Meaning |
|---|---|
| `ACP_COMMAND` | the agent's command line (required) |
| `ACP_HARNESS_NAME` | the name its agent card gives (default `harness-<the command's program>`) |
| `ACP_PROTOCOL` | the model API the agent speaks: `openai` (default), `anthropic` or `gemini`; the last two get the base URL without `/v1`, which they add themselves |
| `ACP_BASE_URL_ENV`, `ACP_API_KEY_ENV`, `ACP_MODEL_ENV` | the env vars the agent reads its endpoint, key and model from (by protocol: `OPENAI_*`, `ANTHROPIC_*`, or `GOOGLE_GEMINI_BASE_URL`, `GEMINI_API_KEY`, `GEMINI_MODEL`) |
| `ACP_SYSTEM_FILE` | a file in the working directory the agent reads as standing instructions (`AGENTS.md`); unset, the system message opens the first prompt |
| `ACP_AUTH_METHOD` | the ACP `authMethod` to authenticate with when the agent asks (default: the first whose id names openai, else its first) |
| `ACP_CONFIG_TEMPLATE`, `ACP_CONFIG_PATH` | for an agent that reads its endpoint from a file: a template in the image, rendered to `~/...` or a path in the working directory. Each conversation's agent then gets a HOME of its own in the workspace, since its model URL is its session's |
| `ACP_MCP` | `session` (default): the bound tools' MCP server goes in `session/new`; `config`: the agent refuses that, and the template names `{mcp_url}`, which is served even with no tools bound |
| `ACP_PRESTART` | a command started before the agent, for one that needs its own server beside it; it listens on `{port}`, and the agent starts once it does |
| `ACP_PRESTART_STATE` | `~/path`, the prestart server's state; when the server will not start on it (it exits before it is ready, three times), the state is moved aside to `<path>.unstartable-<UTC time>` (never deleted), the config rendered again, and the server started on fresh state: the conversation goes on, the conversation so far in the agent's next prompt. Gives the agent a HOME of the conversation's own |
| `ACP_PRESTART_READY` | URLs (space-separated) the prestart server answers 200 on once it is ready, for one that listens before it is (`http://127.0.0.1:{port}/readyz`) |
| `ACP_MAX_LIVE` | at most this many conversations' agents (and prestart servers) kept running; a new one stops the least recently used idle one, which resumes its session when its conversation comes back. Default: no limit (OpenClaw's image sets 2: each conversation's Gateway holds a gigabyte and more) |

The template, `ACP_COMMAND`, `ACP_PRESTART` and `ACP_PRESTART_READY` may name `{base_url}`, `{api_key}`, `{model}`, `{mcp_url}`,
`{cwd}`, `{home}` and `{port}`. The API key is the platform's placeholder: the guardian holds the real one.
A task that brings MCP servers of its own restarts the conversation's agent, which loads its session again
and lists the new tools.

The adapter hands the agent a localhost model URL that adds the session header for it, so an agent that
cannot send custom headers still has its usage attributed. Check the image as any other:
`make harness-conformance IMAGE=<ref>`.

## 2a. Run it for one agent: `type: Custom`

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: researcher, namespace: team-a}
spec:
  harness:
    type: Custom
    image: ghcr.io/you/my-harness:1
    systemMessage: Answer in one paragraph.
    command: ["/my-harness"]            # optional: replaces the image's entrypoint
    args: ["--verbose"]                 # optional
    env:                                # optional: literals, or a Secret or ConfigMap key
    - {name: LOG_LEVEL, value: debug}
    - name: SEARCH_API_TOKEN
      valueFrom: {secretKeyRef: {name: search, key: token}}
  model: {backend: ExternalAPI, provider: openai, model: gpt-4o-mini, apiKeySecret: openai-key}
```

`env` may not set a name the platform sets itself (any `AGENTIDP_*` or `TOOL_*` name, or `HTTP_PROXY`,
`HTTPS_PROXY`, `NO_PROXY`). Changing the image, command, args or env recreates the agent's sandbox, and every
session's, on the new configuration.

## 2b. Offer it to a cluster: a `HarnessClass`

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata:
  name: my-harness            # agents use type: my-harness (or My-Harness)
spec:
  description: Our research harness.
  image:
    repository: ghcr.io/you/my-harness
    digest: sha256:...        # or tag: "1"
  capabilities:
    toolCalling: true         # the harness lets the model call bound tools
    toolProtocols: [mcp]      # add utcp if it reads UTCP manuals
    workspace: false          # true if it works in AGENTIDP_WORKSPACE
    # a2aVersions: ["0.3"]    # only for an image that answers one A2A version; the gateway
    #                         # translates the other, so clients still get both
    # vendorModels: [anthropic]  # its CLI speaks that vendor's protocol: agents may use the
    #                            # vendor's hosted model (docs/guides/vendor-models.md)
    # modelAPI: anthropic     # the model API it calls: openai (Chat Completions, the default),
    #                         # responses, anthropic or gemini (docs/guides/intutic.md)
    # toolGates: true         # it asks AGENTIDP_INTUTIC_GATE_URL before each bound tool call
    #                         # (contract ARC-23); the shim and both SDKs do (docs/guides/intutic.md)
    # intuticHooks: claude-code  # a coding CLI whose own tools Intutic's hook for it gates: the
    #                         # gates sidecar installs it, the harness merges it into its home
    #                         # (AGENTIDP_INTUTIC_HOOKS_HOME; contract ARC-24)
  defaults:
    command: [python3, /app/main.py]   # what the sandbox starts, in place of the image's entrypoint
    env:
    - {name: LOG_LEVEL, value: info}
  # a2aPort: 8081             # with bridge: an image that keeps 8080 for another protocol, and the
  # bridge: {image: ...}      # container that serves the contract beside it (see AgentCore below)
```

```yaml
spec:
  harness:
    type: my-harness
    env:
    - {name: LOG_LEVEL, value: debug}   # overrides the class default of the same name
```

Admission holds agents to the class: a UTCP tool needs `utcp` in `toolProtocols`, a vendor-hosted model needs the
vendor in `vendorModels`, and binding tools to a class
that does not call them, or mounting a workspace it does not use, is admitted with a warning. An agent whose
class does not exist reports `HarnessClassNotFound` until it does. Changing a class (a new image, new defaults)
rolls every agent that runs it.

The chart installs the built-in classes (`kubectl get harnessclasses`) from its `harnessClasses` values; the same
values can pin their images by digest or point them at a mirror.

## 2c. Run it in kagent 1.0 itself: a byo Harness

On kagent 1.0 a Custom or class harness normally runs in agent-sandbox. With `sandbox.enabled: false` it runs
in kagent instead, as a kagent byo Harness: each conversation is a kagent AgentInstance on the namespace's
Substrate worker pool, snapshotted and resumed by kagent. kagent's byo contract is not this platform's
(A2A gRPC, kagent's task store, configuration from kagent's runtime bootstrap bundle), so the image must carry
**arc-kagent-bridge** at `/usr/local/bin/arc-kagent-bridge`. kagent runs the bridge, and the bridge runs your
harness behind it, unchanged, with the contract's environment. The built-in images and harness-echo carry it
already; for your own image, build the bridge (`docker build -f sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile
-t <registry>/arc-kagent-bridge:<tag> .` from this repository; `hack/build-harness-images.sh` does it first) and
copy it in:

```dockerfile
FROM <registry>/arc-kagent-bridge:<tag> AS bridge
FROM python:3.12-slim
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
# ... your harness, as before
```

```yaml
spec:
  harness:
    type: Custom
    image: ghcr.io/you/my-harness@sha256:...   # kagent runs byo images by digest only
    command: [python3, /app/main.py]           # the bridge runs this after itself
  sandbox: {enabled: false}
  tools:
  - {name: search, kind: RemoteMCPServer, toolBindingRef: search-binding}
```

A class offers this with `capabilities.kagentBYO: true`, which needs `defaults.command`; an agent of it still
needs the class's image pinned by `image.digest`. Admission refuses a byo agent whose image is not pinned by
digest, that has no command, whose env takes a value from a Secret or ConfigMap (kagent refuses credential
references for byo), whose tools are not RemoteMCPServers (kagent hands a runtime no other kind), or whose env
would not fit next to kagent's own in the actor's 32 variables.

What changes for the harness: the model is a proxy on localhost that adds the session's own LiteLLM key to
each call, so the harness must send the session header (§5) and needs no key; `AGENTIDP_WORKSPACE` is `/data`,
which kagent keeps across snapshots; and each RemoteMCPServer arrives as `TOOL_<NAME>_*`, `<NAME>` from the
server's host. There is no agent-sandbox pod, NetworkPolicy or guardian sidecar: kagent's own egress gateway
and the worker pool's NetworkPolicy take their place.

## What the platform gives the harness

- **A sandbox**: its own pod, gVisor by default, all capabilities dropped and no service-account token; with
  `sandbox.scope: session`, one per conversation.
- **Pause and resume**: after `sandbox.ttlSeconds` idle, the sandbox is deleted, suspended (keeping
  `sandbox.workspace`), or on GKE snapshotted with its memory.
- **Model access** through the guardian sidecar and the agent's LiteLLM key, attributed per session.
- **Guardrails**: data-loss redaction, loop and cost breakers, approval holds and an egress allowlist.
- **Tools and memory** bound with ToolBindings and MemoryBindings, as `TOOL_*` variables.
- **A network policy** that lets it reach only the platform, and **a gateway address** with an AgentCard. The
  gateway authenticates callers (a JWT, `agentgateway.inboundAuth`) and removes their credential, so the harness
  needs no auth of its own and never sees a caller's token; the verified caller owns the conversation.

## Current limits

- Every built-in class calls its bound tools over MCP and UTCP. The frameworks use their own tool
  interfaces. Claude Code, OpenHands and Goose reach the tools through an MCP server the shim runs on
  localhost (`arc_shim.local_mcp_url`). SWE-agent gets them as a tool bundle, and Aider through a tool
  step before each turn. A Python harness on `arc_shim` gets the same support from
  `arc_shim.turn_tools` (the bound tools, each call recorded as a step of the turn, even when the
  framework calls it on a thread of its own) and `arc_shim.openai_chat_with_tools`; a Go harness gets it from the SDK
  (`sdk/go/arc`), as harness-echo does.
- Through the gateway, clients use A2A JSON-RPC, v1.0 or v0.3, whatever the harness speaks: an existing image that
  answers only one version runs under a class that says so (`capabilities.a2aVersions`), and the session router
  translates the other. Check such an image with `make harness-conformance IMAGE=<ref> ARC_A2A_VERSIONS=0.3`. A harness's own gRPC port is not routed through the gateway.
- A kagent 1.0 byo Harness (2c) reaches only RemoteMCPServer tools, so UTCP manuals and Service tools need
  agent-sandbox; and its model must be OpenAI-compatible or Anthropic, the providers the bridge proxies.
- An agent you run yourself, elsewhere, needs no harness image at all: register it as `type: External`
  ([external-agents.md](external-agents.md)), and the gateway fronts it.

## Claude Code: build it yourself

The `ClaudeCode` harness type (`images/harness-claudecode`) runs Anthropic's Claude Code CLI. The
CLI is proprietary (Anthropic's Commercial Terms of Service), so this project publishes only the
Dockerfile and the adapter, which are Apache-2.0, and never an image. The chart installs the
`claudecode` HarnessClass switched off, with no image.

To use it:

1. Build the image with the pinned CLI version (`CLAUDE_CODE_VERSION` in `hack/versions.env`). The
   build downloads the CLI from npm, under Anthropic's terms, which you accept by building and
   running it:

   ```bash
   hack/build-harness-images.sh claudecode
   ```
2. Push it to your own registry:

   ```bash
   docker tag ghcr.io/intutic/harness-claudecode:dev registry.example.com/harness-claudecode:2.1
   docker push registry.example.com/harness-claudecode:2.1
   ```
3. Enable the class with your image (a digest is required for the kagent 1.0 byo runtime):

   ```bash
   helm upgrade agentidp charts/agent-idp --reuse-values \
     --set harnessClasses.claudecode.enabled=true \
     --set harnessClasses.claudecode.image.repository=registry.example.com/harness-claudecode \
     --set harnessClasses.claudecode.image.tag=2.1
   ```

Claude Code calls the agent's model through the platform's model proxy like every harness, so the
Anthropic access it uses is the provider credential you configure for the platform; it never
receives that credential itself. `dev-values.yaml` enables the class with the locally built
image for kind and CI.


The same goes for `Copilot` (`images/harness-copilot`, GitHub's proprietary CLI), `Antigravity`
(`images/harness-antigravity`, Google's proprietary CLI) and `N8n` (`images/harness-n8n`): n8n's
Sustainable Use License allows internal use but not publishing its image. Build each with
`hack/build-harness-images.sh copilot`, `antigravity` or `n8n`, push it to your registry, and
enable `harnessClasses.copilot`, `harnessClasses.antigravity` or `harnessClasses.n8n` with your
image, as above. Three more are built and enabled the same way (`hack/build-harness-images.sh
<image>`, `harnessClasses.<class>`) because each carries software outside the CNCF licence
allowlist ([license-scan.md](../ecosystem/license-scan.md)), which this project therefore does not
publish:

- `OpenWebUI` (`images/harness-openwebui`): Open WebUI's licence is BSD-3-Clause plus a clause that
  keeps its branding. The adapter leaves the branding as it is.
- `SWEAgent` (`images/harness-sweagent`): SWE-ReX, SWE-agent's runtime, needs `bashlex`
  (GPL-3.0-or-later).
- `Cline` (`images/harness-cline`): Cline installs SAP's `@sap/xssec` and `@sap/xsenv` (SAP
  Developer License, proprietary) for its SAP AI Core provider.

`Cursor` (`images/harness-cursor`) is built the same way, and runs only on
Cursor's own service: run `hack/vendor-smoke.sh cursor` with your key before you enable it
([vendor-models.md](vendor-models.md#6-cursor-the-cursor-class-after-your-smoke-run)).

## AWS Bedrock AgentCore: your own AgentCore Runtime image

An image written to the AgentCore Runtime contract (`POST /invocations` and `GET /ping` on 8080)
runs unchanged. The platform runs a bridge beside it in the sandbox (`arc-agentcore`, the image
`harness-agentcore-bridge`, from `sdk/go/arc/cmd/arc-agentcore`), which serves the Agent Runtime
Contract on another port and calls `/invocations` on localhost:

- the turn's text is the body's `prompt` (`ARC_AGENTCORE_PROMPT_FIELD` names another field);
- the conversation is the AgentCore session (`X-Amzn-Bedrock-AgentCore-Runtime-Session-Id`);
- the call carries the platform's `x-agentidp-session`, for an image that forwards it on its model
  calls, as every harness must for usage to be attributed to the session;
- a streamed answer (`text/event-stream`) is the turn's text as it arrives; a JSON one is read for
  `result`, `response`, `output`, `text` or `message`.

The catalog's `agentcore` class runs a sample (`images/harness-agentcore`). For your own image,
add a class like it, naming your image, the port the bridge serves on and the bridge:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata:
  name: myagentcore
spec:
  image: {repository: registry.example.com/my-agentcore-app, tag: "1.0"}
  a2aPort: 8081
  bridge:
    image: {repository: ghcr.io/intutic/harness-agentcore-bridge, tag: dev}
  capabilities: {toolCalling: true, toolProtocols: [mcp], inputRequired: false}
```

Your image reads the platform's model (`AGENTIDP_MODEL_BASE_URL`, `AGENTIDP_MODEL_NAME`) and tools
(`TOOL_<NAME>_*`) like any harness; the bridge receives the same environment. A bridged class runs
in agent-sandbox only, never as a kagent byo Harness.

An **AgentCore Gateway** is an MCP endpoint, so an agent of any harness can use its tools: bind a
`RemoteMCPServer` that names the Gateway's URL with a ToolBinding whose credential is the
Gateway's bearer token, from a Secret (`credentialSource: secret`) or, to keep a short-lived
OAuth token fresh, from your secret store (`credentialSource: external`). The harness presents the
token as a bearer on every call.
