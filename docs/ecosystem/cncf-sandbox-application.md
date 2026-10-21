# CNCF Sandbox application — draft

**Status:** draft for the maintainers, **not filed**. Applications are GitHub issues on [cncf/sandbox](https://github.com/cncf/sandbox) using its `application.yml` form (checked September 2026; the draft's content refreshed 20 October 2026), titled `[Sandbox] Agent-IDP`. The answers below follow that form's questions, in order.

## Before this can be filed

The form and the Sandbox README require things this repository doesn't have yet:

- [x] **LICENSE file.** Apache-2.0, the canonical text from apache.org ([LICENSE](../../LICENSE)).
- [x] **MAINTAINERS file** ([MAINTAINERS.md](../../MAINTAINERS.md)) — but with one maintainer and the Company column still unset. A single-maintainer project is a standing objection to Sandbox acceptance, so this is filed rather than finished.
- [x] **CONTRIBUTING guide** ([CONTRIBUTING.md](../../CONTRIBUTING.md)) and **Code of Conduct** (CNCF Community Code of Conduct v1.3, verbatim: [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md)).
- [x] **SECURITY.md** ([SECURITY.md](../../SECURITY.md)) — reports go through GitHub private vulnerability reporting.
- [ ] **Public repository under a neutral organization.** The module path is still `github.com/intutic/agent-idp`; the rename is deferred with a runbook ready ([docs/migration/module-rename.md](../migration/module-rename.md)).
- [ ] **Website and public roadmap.** The master plan exists, but not in a public form.
- [ ] **Trademark and account donation** — the form's checkbox commits to donating the name and accounts to CNCF.
- [ ] **Contribution Agreement signatory** for the contributing entity.

## Eligibility risk to address head-on

The Sandbox README points projects that are "primarily Operators enabling another project" elsewhere first, and rules out reference architectures and reference implementations. A reviewer could read Agent-IDP either way, so the answers below make the case explicitly:

- It is not an operator for one project. It is a control plane with its own API: 20 CRDs (`platform.agentidp.io/v1beta1`) covering agent lifecycle, harness classes, tools, memory, model serving, guardrails, approvals, workflows, telemetry, identity, and fleet placement. It composes many upstreams (kagent, agent-sandbox, agentgateway, the Gateway API Inference Extension and llm-d, KubeRay, Argo, Kueue/Volcano, SPIRE, OCM, ESO), and none of them is required to be the one it "enables": an agent can run in kagent, in an agent-sandbox gVisor sandbox, or off the platform entirely.
- It is not a reference implementation. It runs production-shaped workloads with admission policy, metering, and approvals, and it defines a reusable interface of its own: the Agent Runtime Contract (v0.2.1), with a conformance checker and a Go SDK for writing harnesses against it.

If the TOC still sees it as an operator-shaped project, the fallback is to propose the Agent Runtime Contract on its own as a specification, or to contribute pieces to the upstreams (the RFCs in [docs/rfcs/](../rfcs/)).

## Application

**Project summary.** Agent-IDP is a Kubernetes control plane for AI agents: one declarative API to run, govern, meter, and place agents built on any framework, across clusters and jurisdictions.

**Project description.** Organizations adopting agents face the problems platforms faced with containers a decade ago. Every agent framework brings its own runtime, credentials leak into prompts and code, spend is invisible until the invoice, and nobody can answer "which agents can touch customer data, and where do they run?". Agent-IDP makes those concerns declarative Kubernetes resources, reconciled by one operator:

- **Run any agent.** A `ManagedAgent` runs a kagent declarative agent, or any harness that speaks the Agent Runtime Contract, behind one gateway:
  - in an agent-sandbox sandbox (gVisor), one per agent or one per session;
  - inside kagent 1.0, through an in-image bridge;
  - or off the platform altogether (`harness.type: External`), where the gateway adds auth, guardrails and metering.

  A cluster-scoped `HarnessClass` names a harness image and what it can do. The chart ships ten: LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework, Claude Code, OpenHands, goose, Aider and SWE-agent, each calling its bound tools over MCP or UTCP.
- **Broker tools and memory.** `ToolBinding` brokers credentials, from Secrets, External Secrets, or SPIFFE identity with no secret at all. `MemoryBinding` provisions per-agent vector memory with DLP on writes.
- **Govern.** `GuardrailPolicy` covers DLP, prompt injection, egress, and cost and loop breakers. `ApprovalPolicy` and `ApprovalRequest` add human approval enforced by RBAC. `ProviderPolicy` and Tenant residency are enforced at admission and at runtime.
- **Serve models.** A `ModelPool` serves a self-hosted model on vLLM, SGLang, Ollama or Ray Serve. It can be routed through the Gateway API Inference Extension with llm-d's endpoint picker (load- and prefix-cache-aware, with weighted canaries), and autoscaled.
- **Secure the front door.** Inbound JWT authentication at the gateway, for workload service accounts and for people (Dex).
- **Observe.** Per-agent and per-session metering from the model proxy's OpenTelemetry spans and per-call A2A spans, plus behavioral anomaly detection.
- **Record.** An `AgentCard` per agent is a live governance record — owner, permissions, cost, risk — served as the agent's A2A discovery document.
- **Place.** Fleet placement onto Open Cluster Management clusters that satisfy the tenant's data residency.

**Org repo URL / project repo URL.** _To be set after the organization migration._

**Website / roadmap / roadmap context.** _To be published._ The roadmap context is the milestone plan. M0–M37 are complete, each gated by a live end-to-end spec on kind, including:
- A2A v1.0 alongside v0.3;
- MCP 2026-07-28 alongside the handshake revisions;
- Gateway API Inference Extension routing;
- the API at v1beta1.

What remains is trigger-gated, each item with a checkable condition ([docs/roadmap/deferred.md](../roadmap/deferred.md)): removing the kagent 0.10 path at kagent 1.0 GA, and the MCP handshake path when its deprecation window closes, are examples.

**Contributing guide / Code of Conduct / MAINTAINERS / security policy.** All four are in the repository root: [CONTRIBUTING.md](../../CONTRIBUTING.md), [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md) (CNCF v1.3), [MAINTAINERS.md](../../MAINTAINERS.md), [SECURITY.md](../../SECURITY.md). The governance gap that remains is the maintainer count, not the files.

**Standard or specification?** Partly. The [Agent Runtime Contract](../spec/agent-runtime-contract.md) (v0.2.1) is a platform-neutral specification of how an agent platform runs a harness: A2A v1.0 and v0.3, environment-only configuration, bound MCP/UTCP tools, session attribution. It has a conformance checker (`cmd/agent-conformance`, also a single dependency-free file) that every built-in harness passes in CI, and a Go SDK (`sdk/go/arc`). It has been proposed to kagent and agent-sandbox ([docs/rfcs/](../rfcs/)).

**Business separation.** _To be completed by the maintainers:_ how the project is separated from any commercial product or service.

**Why CNCF?** Agents are becoming a workload class on Kubernetes the way batch and ML did, and the pieces they need already live in the cloud native ecosystem: Kubernetes, SPIFFE/SPIRE, OpenTelemetry, Argo, Kueue, KubeRay, Open Cluster Management, External Secrets. Agent-IDP composes them into one governed control plane rather than building new engines — every capability wraps an existing CNCF or Linux Foundation project. A vendor-neutral home keeps that composition neutral as well.

**Benefit to the landscape.** A declarative, vendor-neutral answer to agent governance on Kubernetes, and a shared runtime contract that lets any agent framework run on any conforming platform.

**Cloud native fit.** Operator pattern and CRDs throughout, server-side apply, admission webhooks, CEL validation, workload identity (SPIFFE), OpenTelemetry-based metering, and pull-based multi-cluster placement (OCM).

**Cloud native integration.** Integrates, without forking, with:
- **Kubernetes-SIG / CNCF / Linux Foundation projects:** agent-sandbox, Gateway API and its Inference Extension, SPIRE, OpenTelemetry Collector, Argo Workflows, Kueue, Volcano, KubeRay, Open Cluster Management, External Secrets Operator, Kyverno.
- **AAIF projects:** agentgateway, MCP, A2A.
- **Other upstreams:** kagent, llm-d, gVisor, vLLM, SGLang.

**Cloud native overlap.**
- **kagent** runs agents too, but it is one runtime; Agent-IDP runs kagent agents alongside others and adds governance, metering and placement.
- **agent-sandbox** isolates agent execution, which Agent-IDP uses rather than replaces.
- **Kubeflow and KServe** focus on model training and serving, not agents.

**Similar projects.** kagent, Kagenti, and commercial agent platforms.

**Landscape.** _Proposed category:_ AI / agent platforms.

**License exceptions / non-allowlisted dependencies.** From a scan run 2026-10-20, re-run before filing.

- **Go code: all allowlisted.** go-licenses v2.0.1 over the root module and the 7 nested modules found 226 distinct dependencies: Apache-2.0 (114), BSD-3-Clause (70), MIT (38), ISC (2), BSD-2-Clause (2). The only "unknowns" are this project's own nested modules, which the root LICENSE (Apache-2.0) covers.
- **Third-party material in the repository:** upstream CRDs and kagent protos, all Apache-2.0 (see NOTICE).
- **Images the chart installs:** LiteLLM is MIT outside its `enterprise/` directory, which the chart does not enable. Dex, Milvus and the OpenTelemetry Collector are Apache-2.0. Presidio is MIT. Postgres and pgvector use the PostgreSQL License.
- **Needs an exception, or a change, before filing:**
  - **MinIO (AGPL-3.0)**, installed by default (`minio.enabled: true`) as the in-cluster object store for model artifacts and pipelines. It runs as a separate server the project talks to over S3; nothing links it. There are two routes, and the maintainers choose: request a CNCF license exception for it as a separately deployed service, or turn it off by default (keeping it in `dev-values.yaml`) and document "bring your own S3-compatible store".
  - **Claude Code (proprietary, Anthropic Commercial Terms)**, installed by `images/harness-claudecode` at image build time. The repository holds only the Dockerfile and adapter, and the CLI is downloaded when the image is built. But a project-published harness-claudecode image would redistribute it. The safe route: never publish that image, and document it as build-it-yourself (the chart's HarnessClass then points at the adopter's own registry).
- **Harness images, Python packages:** LangGraph, CrewAI, Microsoft Agent Framework, OpenHands SDK and SWE-agent are MIT. AutoGen is MIT for code (CC-BY-4.0 covers only its docs). Google ADK, Aider and goose are Apache-2.0. LiteLLM is MIT as above.

**Contacts and signatory.** _To be completed by the maintainers._

**Checkboxes:**
- Reusable project, not a reference architecture or implementation — see the eligibility section above.
- Trademarks and accounts donated to CNCF — a maintainer decision.
- CNCF IP Policy — a maintainer decision.
