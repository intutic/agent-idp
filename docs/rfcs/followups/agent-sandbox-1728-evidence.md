# Follow-up for kubernetes-sigs/agent-sandbox#1728 — draft, not posted

**Why now:** the issue was triaged `priority/awaiting-more-evidence`. Below is the evidence, written
to stand alone like the issue itself: no links back to our repository. It is posted only on the
maintainers' go-ahead.

---

Thanks for triaging this. Here is the evidence we have, all of it re-run this week against agent-sandbox v0.5.5:

**The contract has been exercised beyond the two reference harnesses.** We now run 12 harness images through it:
- two reference harnesses (Go and Python);
- five framework adapters: LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework;
- five coding agents: Claude Code, OpenHands, goose, Aider, SWE-agent.

Every one passes the same executable checker in CI, with no per-image exemptions. Running them surfaced three additions, which are now in the contract (v0.2.1). Each stays environment-only, so a warm-pool Sandbox stays interchangeable:
- A2A v1.0 (`SendMessage`, `SendStreamingMessage`) on the same endpoint as v0.3, with the method name telling them apart.
- Bound tools as env (`TOOL_<NAME>_URL`, `_PROTOCOL` mcp|utcp, `_TOKEN`, `_TOOLS` allowlist). The checker verifies a model-driven tool round trip against a real MCP server, including one that speaks only MCP 2026-07-28.
- A session header the harness must forward on its model calls, so per-session cost is attributable without the harness knowing about billing.

**It holds under real gVisor.** Our kind lane now installs runsc (gVisor release 20260831.0) on every node, and every sandboxed agent runs in RuntimeClass `gvisor` → handler `runsc`. The e2e suite checks the handler containerd actually used for the sandbox pod, not just the RuntimeClass name. The reference harnesses and the framework adapters our suite runs in sandboxes (Go echo, Python chat, LangGraph, AutoGen) pass their tool-calling and per-session specs under runsc exactly as they did under runc. The contract still names no RuntimeClass.

**The Sandbox lifecycle parts it relies on** all run under that suite:
- `SandboxTemplate` plus a `SandboxWarmPool` per agent;
- a `SandboxClaim` per agent, or per conversation for session-scoped agents;
- template changes rolling claims that are idle (or on their next resume);
- default-deny NetworkPolicy with per-tool egress.

**Answering our own second question with a data point:** we keep conformance out of the `SandboxTemplate` API. What travels with the template is the image. Whether that image "speaks contract vX" is checked once per image, in CI, by the checker. A field would be a claim no controller verifies.

Happy to paste the checker (one Go file, standard library only) or the reproduction here if useful.
