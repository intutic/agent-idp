# Follow-up for kubernetes-sigs/agent-sandbox#1728 — posted 2026-10-20

Posted as https://github.com/kubernetes-sigs/agent-sandbox/issues/1728#issuecomment-6306718912, after re-running the evidence on agent-sandbox v1.0.5. The text between the `---` lines is what was posted.

**Why now:** the issue was triaged `priority/awaiting-more-evidence`. Below is the evidence, written
to stand alone like the issue itself: no links back to our repository. It is posted only on the
maintainers' go-ahead.

**How to post it** (about ten minutes):
1. **Re-run the evidence on current agent-sandbox first.** The text cites v0.5.5, but agent-sandbox
   shipped v1.0.0 on 2026-08-28 (v1.0.5 is the newest at least two weeks old). Evidence from a release
   two majors back reads as stale to the people who wrote v1.0. Bump `AGENT_SANDBOX_VERSION` (item R1
   in the pending plan), re-run M5, M5b, M29, M31 and M31b under runsc, then change "v0.5.5" below to
   the new version.
2. Re-read the issue (`gh issue view 1728 -R kubernetes-sigs/agent-sandbox --comments`) in case
   something changed. Adjust the opening line if a maintainer has asked a specific question.
3. Copy everything between the two `---` lines below, and paste it as a new comment on
   https://github.com/kubernetes-sigs/agent-sandbox/issues/1728, signed in as the account that filed
   the issue. Post it as written, with no links to this repository ([why](../README.md)).
4. Keep `arc_check.go.txt` ready (this folder). The comment offers to paste the checker, and the
   reply window is short.
5. Record the comment's URL and date in the issue's Outcome cell in [../README.md](../README.md).

Or say so in a Claude Code session, and it posts the comment with `gh issue comment` and records it.

---

Thanks for triaging this. Here is the evidence we have, all of it re-run this week against agent-sandbox v1.0.5:

**The contract has been exercised beyond the two reference harnesses.** We now run 12 harness images through it:
- two reference harnesses (Go and Python);
- five framework adapters: LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework;
- five coding agents: Claude Code, OpenHands, goose, Aider, SWE-agent.

Every one passes the same executable checker in CI, with no per-image exemptions. Running them surfaced three additions, which are now in the contract (v0.2.1). Each stays environment-only, so a warm-pool Sandbox stays interchangeable:
- A2A v1.0 (`SendMessage`, `SendStreamingMessage`) on the same endpoint as v0.3, with the method name telling them apart.
- Bound tools as env (`TOOL_<NAME>_URL`, `_PROTOCOL` mcp|utcp, `_TOKEN`, `_TOOLS` allowlist). The checker verifies a model-driven tool round trip against a real MCP server, including one that speaks only MCP 2026-07-28.
- A session header the harness must forward on its model calls, so per-session cost is attributable without the harness knowing about billing.

**It holds under real gVisor.** Our kind lane now installs runsc (gVisor release 20260831.0) on every node, and sandboxed agents run in RuntimeClass `gvisor` → handler `runsc`. The e2e suite checks the handler containerd actually used for the sandbox pod, not just the RuntimeClass name. All twelve harness images run as sandboxed agents in our e2e suite under runsc, and each completes a model-driven tool round trip through the gateway there, exactly as it did under runc. The contract still names no RuntimeClass. One thing we learned that may be useful to others: `kubectl port-forward` cannot reach a gVisor sandbox's pod. containerd's CRI port-forward dials localhost in the pod's network namespace, while runsc's netstack owns the pod's network, so it fails with "connection refused". Our three specs that port-forward into a pod's loopback-only sidecar run on runc for that reason.

**The Sandbox lifecycle parts it relies on** all run under that suite:
- `SandboxTemplate` plus a `SandboxWarmPool` per agent;
- a `SandboxClaim` per agent, or per conversation for session-scoped agents;
- template changes rolling claims that are idle (or on their next resume);
- default-deny NetworkPolicy with per-tool egress.

**Answering our own second question with a data point:** we keep conformance out of the `SandboxTemplate` API. What travels with the template is the image. Whether that image "speaks contract vX" is checked once per image, in CI, by the checker. A field would be a claim no controller verifies.

Happy to paste the checker (one Go file, standard library only) or the reproduction here if useful.

---
