# Alignment with the Agentic AI Foundation

The [Agentic AI Foundation](https://aaif.io) (AAIF, Linux Foundation) hosts the open protocols and components agent platforms are converging on. As of October 2026 (re-checked against aaif.io/projects on 20 October) its projects are **MCP**, **goose**, **AGENTS.md**, **agentgateway** (joined June 2026), **A2A** (joined August 2026), and **Agent Router** (formerly Envoy AI Gateway, joined September 2026).

Agent-IDP does not reimplement any of them. It is the Kubernetes control plane that runs agents *on* them: each capability is a declarative resource Agent-IDP reconciles, backed by an AAIF project or another upstream engine. This document maps Agent-IDP's API onto that vocabulary, and records where Agent-IDP lags the current specifications.

## Protocol by protocol

### A2A — how agents are invoked and discovered

| A2A concept | Agent-IDP |
|---|---|
| Agent server | Every `ManagedAgent`, whatever its harness, serves A2A JSON-RPC; the contract is [docs/spec/agent-runtime-contract.md](../spec/agent-runtime-contract.md). An agent that runs off the platform is a `ManagedAgent` with `harness.type: External`: the gateway fronts its URL with the same route, guardrails, card and metering. |
| Agent URL | `ManagedAgent.status.endpoint` — always the agent's gateway route, `/a2a/<namespace>/<name>/`. |
| AgentCard (`/.well-known/agent-card.json`) | `AgentCard` resource (M22), one per agent, served by the gateway as the discovery document. Ownership, policies, permissions, cost and risk ride in a `capabilities.extensions[]` entry (`https://agentidp.io/a2a/extensions/agent-card/v1`). |
| Skills | The agent's usable tools (`spec.tools` plus bound `ToolBinding`s). |
| `contextId` | Minted by the gateway when a client omits it; keys an `AgentSession`. |
| Multi-agent workflows | `AgentWorkflow` compiles A2A step calls into an Argo Workflow, with human approval gates between steps. |

**Version status:** Agent-IDP serves A2A **v1.0** (`SendMessage`, `SendStreamingMessage`, `GetTask`, `CancelTask`, `SubscribeToTask`) and **v0.3** (`message/send`, `message/stream`) side by side, on every agent. The gateway and the session router answer each request in the version it was asked in. The served card carries both shapes (`supportedInterfaces[]` and the v0.3 `url`/`protocolVersion`). The Agent Runtime Contract (v0.2) requires v1.0 JSON-RPC of a harness (ARC-12) and checks the optional v1.0 gRPC binding when the card lists it (ARC-13). kagent 1.0 itself speaks v1.0 gRPC, which `arc-kagent-bridge` serves for byo harnesses.

### MCP — how agents reach tools

| MCP concept | Agent-IDP |
|---|---|
| MCP server registration | kagent `RemoteMCPServer` (or a Kubernetes `Service`), referenced from `ManagedAgent.spec.tools`. |
| Credentials for a server | `ToolBinding` brokers them: a projected Secret, an External Secrets Operator secret (M17), or SPIFFE workload identity through the gateway, with no Secret at all (M21). |
| Memory as a tool | `MemoryBinding` provisions per-agent storage and exposes it through the `memory-mcp` MCP server (`memory_write`/`memory_read`/`memory_search`), with DLP on writes. |
| Tool traffic | Through agentgateway on the SPIFFE path; the gateway's backend leg authenticates to the tool with mTLS. |

**Version status:** both revisions. The MCP specification's **2026-07-28** release made the protocol stateless: no `initialize` handshake and no `Mcp-Session-Id`, the version and client info in each request's `_meta`, `MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name` headers that must match the body, `server/discover`, and a required `resultType`.
- **Servers.** `memory-mcp` (and the `mock-mcp` test double) serve it alongside the handshake revisions (2025-11-25 back to 2025-03-26) on one endpoint.
- **Clients.** The harness clients (the Go SDK, and the arc-shim under every built-in harness) try 2026-07-28 first and fall back to `initialize` as the revision's version negotiation specifies. So does kagent 1.0's go-sdk v1.8.0; kagent 0.10's go-sdk v1.6.1 speaks the handshake only, which the servers still answer.
- **Proof.** Both servers are tested against the official go-sdk client in both eras. Conformance check ARC-10c holds a harness to a server that speaks only 2026-07-28.

The handshake path goes when the specification's deprecation window closes and kagent 0.10 is retired ([docs/roadmap/deferred.md](../roadmap/deferred.md)).

### agentgateway — the traffic plane

agentgateway is Agent-IDP's single traffic plane (design decision D14): every agent invocation and every SPIFFE-brokered tool call crosses it. Agent-IDP contributes, through agentgateway's own extension points and no fork:

- an **ext_proc** service that enforces guardrail policy on inbound agent traffic, mints sessions, holds requests for human approval, and serves `AgentCard` discovery documents;
- per-agent `HTTPRoute`/`AgentgatewayBackend` objects, and per-tool SPIFFE backend-TLS policies (`AgentgatewayPolicy`).

### AGENTS.md — agent-facing repository instructions

Agent-IDP's own repository carries an `AGENTS.md`. At the platform level, `ManagedAgent.spec.harness.systemMessage` is the closest analogue — instructions handed to the agent at start. AGENTS.md is a per-repository convention for coding agents, read by the agent from the repository it works in, so the platform doesn't model it. The built-in coding harnesses (Claude Code, OpenHands, goose, Aider, SWE-agent) run their agents unmodified in the sandbox's workspace, so whatever repository instructions each agent reads by its own convention, it reads there.

### goose and Agent Router

- **goose** is one of the ten built-in harnesses: the `goose` HarnessClass runs it behind the Agent Runtime Contract's A2A front door, its bound tools handed to it as `streamable_http` extensions. A `ManagedAgent` with `harness.type: Goose` runs it in a gVisor sandbox like any other harness.
- **Agent Router** (Envoy AI Gateway) overlaps with the LiteLLM-based model routing Agent-IDP uses behind `ModelRoute`/`ProviderPolicy`. Both are OpenAI-compatible, so they're interchangeable at the model base URL the contract hands to harnesses. Choosing between them is future work, not an integration Agent-IDP has.

## Where Agent-IDP adds what the protocols leave open

The AAIF protocols define how agents talk; they deliberately don't define how an organization governs them. Agent-IDP's resources are that layer:

| Concern | Agent-IDP resource |
|---|---|
| Tenancy and data residency | `Tenant`, `Workspace`, `ProviderPolicy` (enforced at admission and runtime, M23) |
| Guardrails (DLP, prompt injection, egress, loop and cost breakers) | `GuardrailPolicy` |
| Human approval | `ApprovalPolicy`, `ApprovalRequest` |
| Telemetry and metering | `TelemetryPolicy`, `AgentSession` |
| Governance record and risk | `AgentCard` |
| Fleet placement across clusters and jurisdictions | `ManagedAgent.spec.placement` on Open Cluster Management (M23) |

These are the parts worth proposing upstream: most directly, the Agent Runtime Contract (drafts in [docs/rfcs/](../rfcs/)) and the AgentCard governance extension to A2A.
