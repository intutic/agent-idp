# Alignment with the Agentic AI Foundation

The [Agentic AI Foundation](https://aaif.io) (AAIF, Linux Foundation) hosts the open protocols and components agent platforms are converging on. As of September 2026 its projects are **MCP**, **goose**, **AGENTS.md**, **agentgateway** (joined June 2026), **A2A** (joined August 2026), and **Agent Router** (formerly Envoy AI Gateway, joined September 2026).

Agent-IDP does not reimplement any of them. It is the Kubernetes control plane that runs agents *on* them: each capability is a declarative resource Agent-IDP reconciles, backed by an AAIF project or another upstream engine. This document maps Agent-IDP's API onto that vocabulary, and records where Agent-IDP lags the current specifications.

## Protocol by protocol

### A2A — how agents are invoked and discovered

| A2A concept | Agent-IDP |
|---|---|
| Agent server | Every `ManagedAgent`, whatever its harness, serves A2A JSON-RPC; the contract is [docs/spec/agent-runtime-contract.md](../spec/agent-runtime-contract.md). |
| Agent URL | `ManagedAgent.status.endpoint` — always the agent's gateway route, `/a2a/<namespace>/<name>/`. |
| AgentCard (`/.well-known/agent-card.json`) | `AgentCard` resource (M22), one per agent, served by the gateway as the discovery document. Ownership, policies, permissions, cost and risk ride in a `capabilities.extensions[]` entry (`https://agentidp.io/a2a/extensions/agent-card/v1`). |
| Skills | The agent's usable tools (`spec.tools` plus bound `ToolBinding`s). |
| `contextId` | Minted by the gateway when a client omits it; keys an `AgentSession`. |
| Multi-agent workflows | `AgentWorkflow` compiles A2A step calls into an Argo Workflow, with human approval gates between steps. |

**Version status:** Agent-IDP speaks A2A **v0.3** (`message/send`), which is what kagent 0.9.x implements. A2A reached **v1.0** in March 2026 (v1.0.1 in May), moving `url`/`protocolVersion` into `supportedInterfaces[]`. The served card already carries both shapes, and the conformance checker accepts either; moving invocation itself to v1.0 waits on the harness runtimes (kagent) supporting it.

### MCP — how agents reach tools

| MCP concept | Agent-IDP |
|---|---|
| MCP server registration | kagent `RemoteMCPServer` (or a Kubernetes `Service`), referenced from `ManagedAgent.spec.tools`. |
| Credentials for a server | `ToolBinding` brokers them: a projected Secret, an External Secrets Operator secret (M17), or SPIFFE workload identity through the gateway, with no Secret at all (M21). |
| Memory as a tool | `MemoryBinding` provisions per-agent storage and exposes it through the `memory-mcp` MCP server (`memory_write`/`memory_read`/`memory_search`), with DLP on writes. |
| Tool traffic | Through agentgateway on the SPIFFE path; the gateway's backend leg authenticates to the tool with mTLS. |

**Version status — a real gap:** the MCP specification's **2026-07-28** release made the protocol stateless: it removed the `initialize` handshake and `Mcp-Session-Id`, added `server/discover`, and made `resultType` a required field on results. `memory-mcp` implements the earlier session model (`initialize`, `tools/list`, `tools/call`), as does the kagent 0.9.x client that calls it. They interoperate with each other, but not with a strict 2026-07-28 peer. Both move together when kagent's MCP client adopts the stateless revision; until then the session model is the contract, and the kagent client version is the trigger.

### agentgateway — the traffic plane

agentgateway is Agent-IDP's single traffic plane (design decision D14): every agent invocation and every SPIFFE-brokered tool call crosses it. Agent-IDP contributes, through agentgateway's own extension points and no fork:

- an **ext_proc** service that enforces guardrail policy on inbound agent traffic, mints sessions, holds requests for human approval, and serves `AgentCard` discovery documents;
- per-agent `HTTPRoute`/`AgentgatewayBackend` objects, and per-tool SPIFFE backend-TLS policies (`AgentgatewayPolicy`).

### AGENTS.md — agent-facing repository instructions

Agent-IDP's own repository carries an `AGENTS.md`. At the platform level, `ManagedAgent.spec.harness.systemMessage` is the closest analogue — instructions handed to the agent at start. AGENTS.md is a per-repository convention for coding agents, read by the agent from the repository it works in, so the platform doesn't need to model it. (Agent-IDP's reference harnesses are protocol demos, not coding agents; none of them reads AGENTS.md.)

### goose and Agent Router

- **goose** is an agent runtime. Under the Agent Runtime Contract it would be one more harness: packaged with an A2A front door, it would run as a `ManagedAgent` like any other. There is no goose integration today.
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
