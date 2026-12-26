# AAIF project proposal: the Agent Runtime Contract (draft, not filed)

**Venue:** an issue on [aaif/project-proposals](https://github.com/aaif/project-proposals) from its
`project-proposal.yml` form, reviewed by the AAIF Technical Committee. Accepted projects are confirmed
by the Governing Board at a lifecycle stage: Sandbox, Growth or Impact (AAIF Project Lifecycle
Policy, `aaif/technical-committee/governance/project-lifecycle-policy.md`, read 2026-10-20).

**What would be proposed:** the Agent Runtime Contract on its own, as a specification with its
conformance checker, Go SDK and Python adapter. The Agent-IDP platform is not part of it. This
matches AAIF's precedent for specifications (TRACE and URACE are proposals under review) and leaves
the platform free for its own home (the CNCF Sandbox draft).

## Before this can be filed

| Requirement (from the form and the lifecycle policy) | Status |
|---|---|
| A public repository holding the project | **Not met.** The contract lives inside the Agent-IDP repository, public since 2026-12-22. Plan: split `docs/spec/agent-runtime-contract.md`, `pkg/harness/conformance`, `cmd/agent-conformance`, `sdk/go/arc` and `images/arc-shim` into their own public repository, keeping the git history of those paths. |
| A publicly accessible issue tracker, and a public contribution process for the specification | Comes with that repository; needs a CONTRIBUTING section on changing the spec (proposal issue, changelog entry, checker change in the same PR). |
| OSI-approved permissive license | Met: Apache-2.0. |
| A working implementation | Met: the checker, the Go SDK, the Python adapter, and every harness image in the catalog, each checked in CI. |
| At least one actively committing maintainer, with documented intent to grow | Met for one maintainer; the intent to grow has to be written into the new repository's GOVERNANCE or MAINTAINERS file. |
| A 1–2 page thesis (Sandbox) | Drafted below. |
| Transfer of trademarks and accounts to the Linux Foundation; a technical charter | **Maintainers' decision.** The form's checkbox commits to it if accepted. |
| Application contacts, and the contributing entity's signatory | **Maintainers' decision.** |
| TC sponsor (optional at submission; a sponsor does the six-month checkpoint) | None identified yet. |

---

## Form answers

**Project Name.** Agent Runtime Contract (ARC)

**Project Description.** The Agent Runtime Contract is a short, platform-neutral specification of
what a container must do to be run as an agent by an agent platform, and what the platform hands it.
It covers four things:

- **Inbound:** A2A JSON-RPC (v1.0 and v0.3) on one port, plus an agent card that doubles as the
  readiness probe. The A2A v1.0 gRPC binding is optional.
- **Configuration:** environment only. That means the model's base URL and name, a system message,
  the public URL, and each bound tool as `TOOL_<NAME>_URL`, `_PROTOCOL` (MCP or UTCP), `_TOKEN` and
  `_TOOLS`. There are no platform files, sidecars or API credentials in the container.
- **Attribution:** the harness forwards a session header on its model calls, so per-conversation
  cost can be attributed without the harness knowing about billing.
- **Security posture:** what the harness must tolerate, which is default-deny networking with egress
  only to its model and tools.

The contract ships with an executable conformance checker (MUST and SHOULD requirements), a Go SDK
for writing a conforming harness, a Python adapter that most of the harness images are built on, and an
in-image bridge that runs a conforming harness as a kagent 1.0 "byo" agent. It was extracted in 2026
from a Kubernetes control plane that runs agents from many frameworks behind one gateway; it is at
v0.6.1.

**Preferred Lifecycle Stage.** Sandbox

**Alignment with AAIF Mission.** AAIF hosts the protocols agents speak: A2A between agents, MCP to
tools, AGENTS.md for repository instructions. What no AAIF project defines is the runtime seam: how a
platform starts an agent built on any framework, configures it, reaches it and attributes its cost.
Every platform invents its own, so a harness built for one doesn't run on another. ARC defines that
seam in terms of AAIF's own protocols (A2A inbound, MCP outbound), so a harness written once runs on
any conforming platform. That is the interoperability the foundation exists for.

**Relation to Existing AAIF Projects.**
- **A2A:** ARC's inbound interface *is* A2A (v1.0 required, v0.3 accepted), and the card is A2A's
  agent card. ARC adds no wire protocol; it adds the runtime rules around A2A.
- **MCP:** bound tools are MCP servers (or UTCP manuals). The checker verifies a model-driven tool
  round trip, including against a server that speaks only MCP 2026-07-28.
- **agentgateway:** the reference platform fronts every conforming harness with agentgateway.
- **goose:** one of the harness images that pass ARC runs goose unmodified.
- **AGENTS.md:** orthogonal. ARC doesn't model repository instructions; coding harnesses read them as
  they always do.

**Example Use Cases and Evidence of Adoption.** Early stage, so intended users and early interest:
- **Agent platform builders** who want to run third-party harnesses without per-framework adapters.
- **Harness and framework authors** who want one target instead of one per platform.
- **Runtime projects:** the contract has been proposed to kagent and to Kubernetes agent-sandbox,
  as the agent-facing half of the API/runtime seam on its roadmap. agent-sandbox triaged it
  `kind/feature`, `priority/awaiting-more-evidence`.

  It has also been proposed to agentgateway, for agent-card serving.

Evidence it works, from the reference platform's CI and live end-to-end suites:
- 12 images pass every check, with no exemptions: two reference harnesses, LangGraph, CrewAI,
  AutoGen, Google ADK, Microsoft Agent Framework, Claude Code, OpenHands, goose, Aider and SWE-agent.
- They run sandboxed under gVisor and complete model-driven tool calls through a gateway.

**Technical Committee Sponsor.** _None identified yet._

**GitHub Repository URL.** _To be created (see "Before this can be filed")._

**License.** Apache-2.0

**Governance Model.** Today, a single maintainer under the reference platform's governance. On
acceptance: LF Minimum Viable Governance, with the spec's MAINTAINERS file as the committer list and
a documented committer-acceptance process.

**CI/CD & Release Workflow.**
- **On every change:** GitHub Actions builds and unit-tests the checker and SDK. A matrix builds
  each harness image and runs the checker against it, with mock model, MCP and UTCP servers.
- **Generated artifacts:** a single-file, dependency-free version of the checker is regenerated
  from source and CI fails when it is stale.
- **Releases:** the spec is versioned with a changelog (v0.1 2026-09-18 to v0.6.1 2026-11-02); the SDK
  is a Go module.

**Public-Facing Contribution Process for Specifications.** _To be written for the new repository:_
a change to the spec is an issue first, then a pull request that changes the spec text, its
changelog and the checker together, so the spec and its test never diverge.

**Publicly Accessible Issue Tracker.** _The new repository's issues._

**External Project Dependencies.**
- Checker and SDK: Go standard library, gRPC and protobuf (Apache-2.0/BSD-3-Clause), a2a-go
  (Apache-2.0). All Go dependencies are allowlisted licenses (Apache-2.0, BSD-2/3-Clause, MIT,
  ISC).
- Python adapter: standard library only.
- The harness images pull each framework under its own license (MIT or Apache-2.0). The Claude Code
  CLI is proprietary, so that image would be documented as build-it-yourself and not published.

**Maintainers & Contributors.** Ishan Gupta (@ishangupta-ds), _affiliation to be stated by the
maintainer._ Intent to grow: seek co-maintainers from the runtime projects it was proposed to
(kagent, agent-sandbox) and from harness authors.

**Leadership Team & Decision Process.** Single maintainer today; decisions by lazy consensus on
spec issues, with the maintainer deciding when there is none. Moving to a multi-organization
maintainer list is the Growth-stage plan below.

**Lifecycle Stage Evidence.** The Sandbox thesis below.

**Security.** No OpenSSF badge yet. The spec's §6 defines the harness's security posture, the
checker includes negative tests (malformed requests, unknown methods), and the SDK carries no
credentials by design (configuration is environment-only, model keys stay with the platform).

**Website URL.** _The new repository's README until there is a site._

**Trademark and accounts.** _Maintainers' decision (the form's checkbox)._

**Application contact name(s) and email(s).** _Maintainers' decision._

**Contributing or sponsoring entity signatory information.** _Maintainers' decision._

---

## Sandbox thesis

**Who would use it.** Three groups, in order of how directly they benefit.

1. **Platform teams running agents on Kubernetes or elsewhere.** They currently write one adapter
   per framework, or accept only one framework. With ARC they run any conforming image, and the
   checker tells them before deployment whether an image will work.
2. **Framework and harness authors.** They get one documented target, an SDK, and a checker they can
   put in CI, instead of a private contract per platform.
3. **Runtime projects** (agent sandboxes, agent controllers). They can adopt the agent-facing half
   of their API/runtime seam instead of inventing one.

**Why it matters before adoption.** The cost of a missing runtime interface compounds. Container
runtimes before CRI are the precedent: each platform's private contract became a migration problem
once there were many. Agents are at that point now. A2A and MCP standardized the conversations, not
the runtime. ARC is small (environment-only configuration and one port) and built from AAIF's own
protocols, so standardizing it early is cheap and keeps platforms from diverging further. A neutral
home matters more than usual here, because a runtime contract owned by one platform is a contract
other platforms won't adopt.

**What would justify Growth graduation.**
- **Adoption:** at least two unaffiliated organizations running conforming harnesses in production
  on their own platform, or a runtime project referencing ARC as its harness interface.
- **Community:** commits from at least two organizations over six months, named committers, and a
  documented committer-acceptance process.
- **Plan:** a growth plan accepted by a TC sponsor, including what "Impact" would mean. A candidate
  definition: a second independent conforming platform, and the checker run in a framework's own CI.

**Early external interest.** Proposals filed with kagent (kagent-dev/kagent#2884) and Kubernetes
agent-sandbox (kubernetes-sigs/agent-sandbox#1728, triaged `priority/awaiting-more-evidence`), and an
agent-card proposal with agentgateway (#3587). No maintainer has replied yet; this application should
say so plainly rather than overstate it.
