# CNCF Sandbox application — draft

**Status:** draft for the maintainers, **not filed**. Applications are GitHub issues on [cncf/sandbox](https://github.com/cncf/sandbox) using its `application.yml` form (checked September 2026; the draft's content refreshed 13 November 2026), titled `[Sandbox] Agent-IDP`. The answers below follow that form's questions, in order.

## Before this can be filed

The form and the Sandbox README require things this repository doesn't have yet:

- [x] **LICENSE file.** Apache-2.0, the canonical text from apache.org ([LICENSE](../../LICENSE)).
- [x] **MAINTAINERS file** ([MAINTAINERS.md](../../MAINTAINERS.md)) — but with one maintainer (Intutic AI). A single-maintainer project is a standing objection to Sandbox acceptance, so this is filed rather than finished.
- [x] **CONTRIBUTING guide** ([CONTRIBUTING.md](../../CONTRIBUTING.md)) and **Code of Conduct** (CNCF Community Code of Conduct v1.3, verbatim: [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md)).
- [x] **SECURITY.md** ([SECURITY.md](../../SECURITY.md)) — reports go through GitHub private vulnerability reporting.
- [ ] **Pull-request refs purged.** GitHub still serves pre-rewrite commits under PRs #1–#10, with the GCP project ID and an old author address (checked 2026-11-13); only GitHub Support can remove them ([maintainer-decisions.md](maintainer-decisions.md), item 1).
- [ ] **Public repository under a neutral organization.** The module path is still `github.com/intutic/agent-idp`; the rename is deferred with a runbook ready ([docs/migration/module-rename.md](../migration/module-rename.md)).
- [ ] **Website and public roadmap.** The master plan exists, but not in a public form.
- [ ] **Trademark and account donation** — the form's checkbox commits to donating the name and accounts to CNCF.
- [ ] **Contribution Agreement signatory** for the contributing entity.
- [ ] **Licence findings settled.** The 2026-11-13 scan left SWE-agent's GPL-3.0 `bashlex`, Cline's proprietary SAP packages, and 72 transitive packages in 23 images under non-allowlisted licences: each needs an exception request or its image shipped unpublished ([license-scan.md](license-scan.md)).

## Eligibility risk to address head-on

The Sandbox README points projects that are "primarily Operators enabling another project" elsewhere first, and rules out reference architectures and reference implementations. A reviewer could read Agent-IDP either way, so the answers below make the case explicitly:

- It is not an operator for one project. It is a control plane with its own API: 26 CRDs (`platform.agentidp.io/v1beta1`) covering agent lifecycle, harness and sandbox classes, sandboxes as a service, tools, memory, model serving and builds, guardrails, approvals, workflows, telemetry, identity, fleet placement and an inventory of the upstreams a cluster runs. It composes many upstreams (kagent and Agent Substrate, agent-sandbox, agentgateway, the Gateway API Inference Extension and llm-d, KubeRay, Argo, Kueue/Volcano, KEDA, KAITO, SPIRE, OCM, Karmada, ESO), and none of them is required to be the one it "enables": an agent can run in kagent on Agent Substrate, in an agent-sandbox sandbox (gVisor or Kata), or off the platform entirely.
- It is not a reference implementation. It runs production-shaped workloads with admission policy, metering, and approvals, and it defines a reusable interface of its own: the Agent Runtime Contract (v0.2.1), with a conformance checker and a Go SDK for writing harnesses against it.

If the TOC still sees it as an operator-shaped project, the fallback is to propose the Agent Runtime Contract on its own as a specification, or to contribute pieces to the upstreams (the RFCs in [docs/rfcs/](../rfcs/)).

## Application

**Project summary.** Agent-IDP is a Kubernetes control plane for AI agents: one declarative API to run, govern, meter, and place agents built on any framework, across clusters and jurisdictions.

**Project description.** Organizations adopting agents face the problems platforms faced with containers a decade ago. Every agent framework brings its own runtime, credentials leak into prompts and code, spend is invisible until the invoice, and nobody can answer "which agents can touch customer data, and where do they run?". Agent-IDP makes those concerns declarative Kubernetes resources, reconciled by one operator:

- **Run any agent.** A `ManagedAgent` runs a kagent declarative agent, or any harness that speaks the Agent Runtime Contract, behind one gateway:
  - in an agent-sandbox sandbox (gVisor), one per agent or one per session;
  - inside kagent 1.0, through an in-image bridge;
  - or off the platform altogether (`harness.type: External`), where the gateway adds auth, guardrails and metering.

  A cluster-scoped `HarnessClass` names a harness image and what it can do. The chart ships 43, from agent frameworks (LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework, PydanticAI, Strands, Mastra, the OpenAI Agents SDK and more) to coding agents (OpenHands, goose, Aider, SWE-agent, Codex, Gemini CLI, Cline and more), each calling its bound tools over MCP or UTCP. Six ship off and without an image, for the adopter to build: five because their license forbids publishing them (Claude Code, Cursor, Copilot, Antigravity, n8n), and Open WebUI because its license is outside the CNCF allowlist.
- **Sandbox.** A cluster-scoped `SandboxClass` names a sandbox provider — agent-sandbox (a RuntimeClass: gVisor, Kata) or Agent Substrate (gVisor or microVM actors, suspended when idle) — and a `SandboxService` serves sandboxes to code-running agents, with idle suspend and per-tenant metering.
- **Broker tools and memory.** `ToolBinding` brokers credentials, from Secrets, External Secrets, or SPIFFE identity with no secret at all. `MemoryBinding` provisions per-agent vector memory with DLP on writes.
- **Govern.** `GuardrailPolicy` covers DLP, prompt injection, egress, and cost and loop breakers. `ApprovalPolicy` and `ApprovalRequest` add human approval enforced by RBAC. `ProviderPolicy` and Tenant residency are enforced at admission and at runtime.
- **Serve and build models.** A `ModelPool` serves a self-hosted model on vLLM, SGLang, Ollama or Ray Serve, on the GPU model it asks for (whole, time-shared, MPS, MIG or a DRA claim). It can be routed through the Gateway API Inference Extension with llm-d's endpoint picker (load- and prefix-cache-aware, with weighted canaries), and autoscaled on queue depth. A `ModelBuild` fine-tunes (Unsloth) or trains with reinforcement learning (OpenRL) as an Argo workflow and registers the result.
- **Secure the front door.** Inbound JWT authentication at the gateway, for workload service accounts and for people (Dex).
- **Observe.** Per-agent and per-session metering from the model proxy's OpenTelemetry spans and per-call A2A spans, plus behavioral anomaly detection.
- **Record.** An `AgentCard` per agent is a live governance record — owner, permissions, cost, risk — served as the agent's A2A discovery document.
- **Place.** Fleet placement onto Open Cluster Management or Karmada clusters, and vClusters, that satisfy the tenant's data residency and offer the agent's sandbox class.
- **Run anywhere Kubernetes runs.** kind, GKE, and OpenShift/OKD through the same Helm chart, beside Open Data Hub.

**Org repo URL / project repo URL.** _To be set after the organization migration._

**Website / roadmap / roadmap context.** _To be published._ The roadmap context is the milestone plan. M0–M56 are complete, each gated by a live end-to-end spec on kind (and, where kind cannot, on GKE or OKD lanes recorded in [docs/lanes/live-gke-lanes.md](../lanes/live-gke-lanes.md)), including:
- A2A v1.0 alongside v0.3;
- MCP 2026-07-28;
- Gateway API Inference Extension routing;
- the API at v1beta1;
- kagent 1.0 and Agent Substrate 1.0;
- the provider-hub slices ([docs/roadmap/provider-hub.md](../roadmap/provider-hub.md)): sandbox classes, fleet placement by class, GPU sharing and DRA, RL builds, the upstream inventory, OpenShift.

What remains is trigger-gated, each item with a checkable condition ([docs/roadmap/deferred.md](../roadmap/deferred.md)): KAITO's embedder widening, which waits on a KAITO release, is an example.

**Contributing guide / Code of Conduct / MAINTAINERS / security policy.** All four are in the repository root: [CONTRIBUTING.md](../../CONTRIBUTING.md), [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md) (CNCF v1.3), [MAINTAINERS.md](../../MAINTAINERS.md), [SECURITY.md](../../SECURITY.md). The governance gap that remains is the maintainer count, not the files.

**Standard or specification?** Partly. The [Agent Runtime Contract](../spec/agent-runtime-contract.md) (v0.2.1) is a platform-neutral specification of how an agent platform runs a harness: A2A v1.0 and v0.3, environment-only configuration, bound MCP/UTCP tools, session attribution. It has a conformance checker (`cmd/agent-conformance`, also a single dependency-free file) that every built-in harness passes in CI, and a Go SDK (`sdk/go/arc`). It has been proposed to kagent and agent-sandbox ([docs/rfcs/](../rfcs/)).

**Business separation.** _To be completed by the maintainers:_ how the project is separated from any commercial product or service.

**Why CNCF?** Agents are becoming a workload class on Kubernetes the way batch and ML did, and the pieces they need already live in the cloud native ecosystem: Kubernetes, SPIFFE/SPIRE, OpenTelemetry, Argo, Kueue, KubeRay, Open Cluster Management, External Secrets. Agent-IDP composes them into one governed control plane rather than building new engines — every capability wraps an existing CNCF or Linux Foundation project. A vendor-neutral home keeps that composition neutral as well.

**Benefit to the landscape.** A declarative, vendor-neutral answer to agent governance on Kubernetes, and a shared runtime contract that lets any agent framework run on any conforming platform.

**Cloud native fit.** Operator pattern and CRDs throughout, server-side apply, admission webhooks, CEL validation, workload identity (SPIFFE), OpenTelemetry-based metering, and pull-based multi-cluster placement (OCM).

**Cloud native integration.** Integrates, without forking, with:
- **Kubernetes-SIG / CNCF / Linux Foundation projects:** agent-sandbox, Gateway API and its Inference Extension, SPIRE, OpenTelemetry Collector, Argo Workflows, Kueue, Volcano, KubeRay, KEDA, KAITO, Open Cluster Management, Karmada, External Secrets Operator, Kyverno, Kata Containers.
- **AAIF projects:** agentgateway, MCP, A2A.
- **Other upstreams:** kagent and Agent Substrate, llm-d, gVisor, vLLM, SGLang, vCluster, OpenRL; Open Data Hub alongside.

**Cloud native overlap.**
- **kagent** runs agents too, but it is one runtime; Agent-IDP runs kagent agents alongside others and adds governance, metering and placement.
- **agent-sandbox** isolates agent execution, which Agent-IDP uses rather than replaces.
- **Kubeflow and KServe** focus on model training and serving, not agents.

**Similar projects.** kagent, Kagenti, and commercial agent platforms.

**Landscape.** _Proposed category:_ AI / agent platforms.

**License exceptions / non-allowlisted dependencies.** From a full scan run 2026-11-13 ([license-scan.md](license-scan.md)): go-licenses over all 9 Go modules, and a syft SBOM of every image the project would publish (42 harness images, 15 platform images; 3,440 packages).

- **Go code: all allowlisted.** 222 packages: Apache-2.0 (88), BSD-3-Clause (73), MIT (39), MIT-0 (9), ISC (2), BSD-2-Clause (2), and the project's own.
- **Third-party material in the repository:** upstream CRDs, kagent's protos and Agent Substrate's proto, all Apache-2.0 (see NOTICE).
- **Images the chart installs from their publishers:** LiteLLM is MIT outside its `enterprise/` directory, which the chart does not enable. Dex, Milvus and the OpenTelemetry Collector are Apache-2.0. Presidio is MIT. Postgres and pgvector use the PostgreSQL License. rclone, the object-store client, is MIT.
- **Not published, so not counted:** MinIO (AGPL-3.0) is off by default, with a bring-your-own `objectStore` and rclone in place of `mc` (decided 2026-10-23). Six harness images are built by the adopter and never published, their classes shipped off: Claude Code, Cursor, Copilot and Antigravity (proprietary CLIs), n8n (Sustainable Use License), and Open WebUI (BSD-3-Clause plus a branding clause; decided 2026-11-13).
- **Project images: 3,351 of 3,440 packages allowlisted.** certifi (MPL-2.0) and sharp's libvips (LGPL) are under blanket exceptions. One proprietary package, `lmnr-claude-code-proxy` in the OpenHands image, is now removed (2026-11-13). The rest:
  - **Open, a decision:** SWE-agent's image carries `bashlex` (GPL-3.0-or-later, needed by SWE-ReX), and Cline's carries SAP's `@sap/xssec` and `@sap/xsenv` (SAP Developer License, proprietary, through its SAP AI Core provider). Either image can ship build-it-yourself like Open WebUI.
  - **Open, exceptions or unpublished images:** 72 transitive packages in 23 images are under licences not on the allowlist, mostly permissive or weak copyleft: MPL-2.0 (tqdm, orjson, pathspec and others), LGPL (func-timeout, setuptools' vendored autocommand), Unlicense, BlueOak-1.0.0, CNRI-Python (regex), CC0-1.0, Unicode-3.0 and others. [license-scan.md](license-scan.md) lists them by image. Each needs an exception request, unless its image ships unpublished. The other 33 images are entirely allowlisted.

**Contacts and signatory.** _To be completed by the maintainers._

**Checkboxes:**
- Reusable project, not a reference architecture or implementation — see the eligibility section above.
- Trademarks and accounts donated to CNCF — a maintainer decision.
- CNCF IP Policy — a maintainer decision.
