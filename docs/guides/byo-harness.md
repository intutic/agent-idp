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
  tools the model may be offered), and call a bound tool when its model asks.

It never receives a model credential: the base URL is a platform proxy that holds it.

For a Python framework, the quickest route is `images/arc-shim/arc_shim.py`: subclass `Adapter`, implement
`reply(prompt, history, session_id, context_id)`, and call `arc_shim.serve(...)`. The shim handles the card,
both JSON-RPC versions, the error codes, the session header and the tool clients. `images/harness-langgraph/` is
a worked example.

For Go, use the SDK in `sdk/go/arc` (module `github.com/intutic/agent-idp/sdk/go/arc`): give `arc.Agent` a `Reply`
function and call `arc.Serve`. It serves the card and both JSON-RPC versions, and A2A v1.0 gRPC when
`ARC_GRPC_PORT` is set. It keeps each conversation's history, and `Runtime.Chat` calls the model with the session
header and runs the bound tools the model asks for. `images/harness-echo/` is the example.

Check the image before deploying it. This runs it next to a mock model and prints one line per requirement:

```sh
make harness-conformance IMAGE=ghcr.io/you/my-harness:1
```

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
  defaults:
    env:
    - {name: LOG_LEVEL, value: info}
```

```yaml
spec:
  harness:
    type: my-harness
    env:
    - {name: LOG_LEVEL, value: debug}   # overrides the class default of the same name
```

Admission holds agents to the class: a UTCP tool needs `utcp` in `toolProtocols`, and binding tools to a class
that does not call them, or mounting a workspace it does not use, is admitted with a warning. An agent whose
class does not exist reports `HarnessClassNotFound` until it does. Changing a class (a new image, new defaults)
rolls every agent that runs it.

The chart installs the built-in classes (`kubectl get harnessclasses`) from its `harnessClasses` values; the same
values can pin their images by digest or point them at a mirror.

## What the platform gives the harness

- **A sandbox**: its own pod, gVisor by default, all capabilities dropped and no service-account token; with
  `sandbox.scope: session`, one per conversation.
- **Pause and resume**: after `sandbox.ttlSeconds` idle, the sandbox is deleted, suspended (keeping
  `sandbox.workspace`), or on GKE snapshotted with its memory.
- **Model access** through the guardian sidecar and the agent's LiteLLM key, attributed per session.
- **Guardrails**: data-loss redaction, loop and cost breakers, approval holds and an egress allowlist.
- **Tools and memory** bound with ToolBindings and MemoryBindings, as `TOOL_*` variables.
- **A network policy** that lets it reach only the platform, and **a gateway address** with an AgentCard.

## Current limits

- Every built-in class calls its bound tools over MCP and UTCP. The frameworks use their own tool
  interfaces. Claude Code, OpenHands and Goose reach the tools through an MCP server the shim runs on
  localhost (`arc_shim.local_mcp_url`). SWE-agent gets them as a tool bundle, and Aider through a tool
  step before each turn. A Python harness on `arc_shim` gets the same support from
  `arc_shim.bound_tools` and `arc_shim.openai_chat_with_tools`. `harness-echo` does not call tools yet.
- Through the gateway, clients use A2A JSON-RPC, v1.0 or v0.3, whatever the harness speaks: an existing image that
  answers only one version runs under a class that says so (`capabilities.a2aVersions`), and the session router
  translates the other. Check such an image with `make harness-conformance IMAGE=<ref> ARC_A2A_VERSIONS=0.3`. On
  kagent 0.10, kagent's own server answers Declarative agents in v0.3, and the router translates v1.0 for them the
  same way. A harness's own gRPC port is not routed through the gateway.
- On kagent 1.0, a harness other than `Declarative` runs in agent-sandbox; `sandbox.enabled: false` is refused
  for it.
