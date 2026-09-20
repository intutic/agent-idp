# CNCF Sandbox application — draft

**Status:** draft for the maintainers, **not filed**. Applications are GitHub issues on [cncf/sandbox](https://github.com/cncf/sandbox) using its `application.yml` form (checked September 2026), titled `[Sandbox] Agent-IDP`. The answers below follow that form's questions, in order.

## Before this can be filed

The form and the Sandbox README require things this repository doesn't have yet:

- [x] **LICENSE file.** Apache-2.0, the canonical text from apache.org ([LICENSE](../../LICENSE)).
- [x] **MAINTAINERS file** ([MAINTAINERS.md](../../MAINTAINERS.md)) — but with one maintainer and the Company column still unset. A single-maintainer project is a standing objection to Sandbox acceptance, so this is filed rather than finished.
- [x] **CONTRIBUTING guide** ([CONTRIBUTING.md](../../CONTRIBUTING.md)) and **Code of Conduct** (CNCF Community Code of Conduct v1.3, verbatim: [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md)).
- [x] **SECURITY.md** ([SECURITY.md](../../SECURITY.md)) — reports go through GitHub private vulnerability reporting.
- [ ] **Public repository under a neutral organization.** The module path is still `github.com/ishangupta-ds/agent-idp`; the rename is deferred with a runbook ready ([docs/migration/module-rename.md](../migration/module-rename.md)).
- [ ] **Website and public roadmap.** The master plan exists, but not in a public form.
- [ ] **Trademark and account donation** — the form's checkbox commits to donating the name and accounts to CNCF.
- [ ] **Contribution Agreement signatory** for the contributing entity.

## Eligibility risk to address head-on

The Sandbox README points projects that are "primarily Operators enabling another project" elsewhere first, and rules out reference architectures and reference implementations. A reviewer could read Agent-IDP either way, so the answers below make the case explicitly:

- It is not an operator for one project. It is a control plane with its own API: 19 CRDs covering agent lifecycle, tools, memory, guardrails, approvals, workflows, telemetry, identity, and fleet placement. It composes many upstreams (kagent, agent-sandbox, agentgateway, KubeRay, Argo, Kueue/Volcano, SPIRE, OCM, ESO), and none of them is required to be the one it "enables".
- It is not a reference implementation. It runs production-shaped workloads with admission policy, metering, and approvals, and it defines a reusable interface of its own: the Agent Runtime Contract, with a conformance tool.

If the TOC still sees it as an operator-shaped project, the fallback is to propose the Agent Runtime Contract on its own as a specification, or to contribute pieces to the upstreams (the RFCs in [docs/rfcs/](../rfcs/)).

## Application

**Project summary.** Agent-IDP is a Kubernetes control plane for AI agents: one declarative API to run, govern, meter, and place agents built on any framework, across clusters and jurisdictions.

**Project description.** Organizations adopting agents face the problems platforms faced with containers a decade ago. Every agent framework brings its own runtime, credentials leak into prompts and code, spend is invisible until the invoice, and nobody can answer "which agents can touch customer data, and where do they run?". Agent-IDP makes those concerns declarative Kubernetes resources, reconciled by one operator:

- **Run any agent.** A `ManagedAgent` runs kagent-routed, sandboxed (agent-sandbox), or bring-your-own agents behind one gateway, as long as they speak the Agent Runtime Contract.
- **Broker tools and memory.** `ToolBinding` brokers credentials, from Secrets, External Secrets, or SPIFFE identity with no secret at all. `MemoryBinding` provisions per-agent vector memory with DLP on writes.
- **Govern.** `GuardrailPolicy` covers DLP, prompt injection, egress, and cost and loop breakers. `ApprovalPolicy` and `ApprovalRequest` add human approval enforced by RBAC. `ProviderPolicy` and Tenant residency are enforced at admission and at runtime.
- **Observe.** Per-agent and per-session metering from the model proxy's OpenTelemetry spans, plus behavioral anomaly detection.
- **Record.** An `AgentCard` per agent is a live governance record — owner, permissions, cost, risk — served as the agent's A2A discovery document.
- **Place.** Fleet placement onto Open Cluster Management clusters that satisfy the tenant's data residency.

**Org repo URL / project repo URL.** _To be set after the organization migration._

**Website / roadmap / roadmap context.** _To be published._ The roadmap context is the milestone plan: M0–M25 are complete. Next are A2A v1.0 and MCP 2026-07-28 support, Gateway API–based model routing, and stabilizing the API to v1beta1.

**Contributing guide / Code of Conduct / MAINTAINERS / security policy.** All four are in the repository root: [CONTRIBUTING.md](../../CONTRIBUTING.md), [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md) (CNCF v1.3), [MAINTAINERS.md](../../MAINTAINERS.md), [SECURITY.md](../../SECURITY.md). The governance gap that remains is the maintainer count, not the files.

**Standard or specification?** Partly. The [Agent Runtime Contract](../spec/agent-runtime-contract.md) is a platform-neutral specification of how an agent platform runs a harness, with a conformance checker (`cmd/agent-conformance`).

**Business separation.** _To be completed by the maintainers:_ how the project is separated from any commercial product or service.

**Why CNCF?** Agents are becoming a workload class on Kubernetes the way batch and ML did, and the pieces they need already live in the cloud native ecosystem: Kubernetes, SPIFFE/SPIRE, OpenTelemetry, Argo, Kueue, KubeRay, Open Cluster Management, External Secrets. Agent-IDP composes them into one governed control plane rather than building new engines — every capability wraps an existing CNCF or Linux Foundation project. A vendor-neutral home keeps that composition neutral as well.

**Benefit to the landscape.** A declarative, vendor-neutral answer to agent governance on Kubernetes, and a shared runtime contract that lets any agent framework run on any conforming platform.

**Cloud native fit.** Operator pattern and CRDs throughout, server-side apply, admission webhooks, CEL validation, workload identity (SPIFFE), OpenTelemetry-based metering, and pull-based multi-cluster placement (OCM).

**Cloud native integration.** Integrates, without forking, with:
- **Kubernetes-SIG / CNCF / Linux Foundation projects:** agent-sandbox, Gateway API, SPIRE, OpenTelemetry Collector, Argo Workflows, Kueue, Volcano, KubeRay, Open Cluster Management, External Secrets Operator, Kyverno.
- **AAIF projects:** agentgateway, MCP, A2A.
- **Other upstreams:** kagent.

**Cloud native overlap.**
- **kagent** runs agents too, but it is one runtime; Agent-IDP runs kagent agents alongside others and adds governance, metering and placement.
- **agent-sandbox** isolates agent execution, which Agent-IDP uses rather than replaces.
- **Kubeflow and KServe** focus on model training and serving, not agents.

**Similar projects.** kagent, Kagenti, and commercial agent platforms.

**Landscape.** _Proposed category:_ AI / agent platforms.

**License exceptions / non-allowlisted dependencies.** _To be answered from a license scan of `go.mod` and the images this chart installs, run before filing._ No scan has been run yet.

**Contacts and signatory.** _To be completed by the maintainers._

**Checkboxes:**
- Reusable project, not a reference architecture or implementation — see the eligibility section above.
- Trademarks and accounts donated to CNCF — a maintainer decision.
- CNCF IP Policy — a maintainer decision.
