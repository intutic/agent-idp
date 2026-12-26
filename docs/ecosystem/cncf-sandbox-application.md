# CNCF Sandbox application — draft

**Status:** draft for the maintainers, **not filed**. An application is a GitHub issue on [cncf/sandbox](https://github.com/cncf/sandbox) from its `application.yml` form, titled `[Sandbox] Agent-IDP`. The answers below follow that form field by field, as it stood on 26 December 2026 (last changed 29 October 2026). Read the live form again before filing.

## Before this can be filed

**Not before 20 March 2027.** The form closes applications from repositories less than six months old. The pre-review reads the repository's creation date on GitHub, which is 20 September 2026 (the first commit is from 16 August 2026). Moving to another organization must be a GitHub **transfer**, which keeps that date; a new repository would start the six months again.

What the form requires, and where it stands:

- [x] **Apache-2.0** ([LICENSE](../../LICENSE)), and a [NOTICE](../../NOTICE) for the material copied from upstreams.
- [x] **MAINTAINERS file** with name, GitHub ID and company ([MAINTAINERS.md](../../MAINTAINERS.md)).
- [x] **Contributing guide**, with the Developer Certificate of Origin sign-off that CNCF's IP policy asks for ([CONTRIBUTING.md](../../CONTRIBUTING.md)), **Code of Conduct** (CNCF v1.3, [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md)) and **security policy** ([SECURITY.md](../../SECURITY.md)).
- [x] **Public repository** (since 2026-12-22) and a **public roadmap** ([ROADMAP.md](../../ROADMAP.md)).
- [ ] **Six months of age:** 20 March 2027.
- [ ] **A name that uses no existing trademark.** The form has a checkbox for it.
- [ ] **Licence findings:** 52 transitive packages in 23 optional images (below).
- [ ] **Answers only the maintainers can give:** the business separation, the contacts and the signatory, and the trademark and IP-policy checkboxes.

What helps and is not required: maintainers from more than one employer (there is one maintainer today), an adopters list, a website, and a neutral GitHub organization. The Contribution Agreement comes after filing, and has to be signed before the TOC finishes its vote.

## Eligibility risks to address head-on

**Operator or reference implementation.** The Sandbox README sends projects that are "primarily Operators enabling another project" elsewhere first, and rules out reference architectures and reference implementations. A reviewer could read Agent-IDP either way, so the answers make the case explicitly:

- It is not an operator for one project. It is a control plane with its own API: 30 CRDs (`platform.agentidp.io/v1beta1`) covering agent lifecycle, harness and sandbox classes, sandboxes as a service, tools, memory, model serving and builds, guardrails, approvals, workflows, telemetry, identity, fleet placement and an inventory of the upstreams a cluster runs. No upstream is required to be the one it "enables": an agent can run in kagent on Agent Substrate, in an agent-sandbox sandbox (gVisor or Kata), or off the platform entirely.
- It is not a reference implementation. It is one Helm chart that any organization can install and configure, and it defines a reusable interface of its own: the Agent Runtime Contract (v0.6.1), with a conformance checker and a Go SDK for writing harnesses against it.

**Overlap with CAIPE.** [CAIPE](https://github.com/caipe-io/ai-platform-engineering) entered the Sandbox on 28 September 2026 and also describes itself as a shared control plane for agents. The overlap answer below says how the two differ. Talk to its maintainers before filing.

If the TOC still sees an operator-shaped project, the fallback is to propose the Agent Runtime Contract on its own as a specification, or to contribute pieces to the upstreams (the RFCs in [docs/rfcs/](../rfcs/)).

## Application

### Basic project information

**Project summary.** Agent-IDP is a Kubernetes control plane for AI agents: one declarative API to run, govern, meter and place agents built on any framework.

**Project description** (the form asks for 100 to 300 words; this is 246).

Organizations adopting AI agents meet the problems they met with containers a decade ago. Every agent framework brings its own runtime, credentials leak into prompts and code, spend is invisible until the invoice, and nobody can say which agents can touch customer data or where they run. Agent-IDP makes those concerns declarative Kubernetes resources, reconciled by one operator.

- **Run any agent.** A `ManagedAgent` runs a kagent agent, or any harness that speaks the Agent Runtime Contract, behind one gateway: in a sandbox (gVisor or Kata), inside kagent, or off the platform. The chart ships 43 harness classes, from LangGraph and CrewAI to coding agents.
- **Govern.** Guardrails (data loss, prompt injection, egress, cost and loop limits), human approvals enforced by RBAC, and provider and data-residency policy, checked at admission and at run time.
- **Broker tools and memory.** Credentials come from Secrets, External Secrets or SPIFFE identity, and never reach the agent. Vector memory is provisioned per agent.
- **Meter.** Tokens, GPU and sandbox time per agent, session and tenant, over OpenTelemetry, with findings on idle or oversized resources.
- **Serve and build models.** vLLM, SGLang, Ollama and Ray Serve, with autoscaling and inference-aware routing; fine-tuning on Argo Workflows.
- **Place.** Agents go to the Open Cluster Management or Karmada clusters that satisfy a tenant's data residency.

It composes existing projects rather than building engines, and its runtime contract, with a conformance checker and a Go SDK, lets an agent built on any framework run on any platform that implements it.

**Project vs reference architecture.** Checkbox: a reusable project. See the eligibility section above.

### Project details

**Org repo URL.** N/A. The `intutic` organization holds other repositories, which are not in scope.

**Project repo URL.** https://github.com/intutic/agent-idp

**Additional repos in scope.** None.

**Website URL.** The repository URL again, which the form accepts from a project without a website.

**Roadmap.** https://github.com/intutic/agent-idp/blob/main/ROADMAP.md

**Roadmap context.** Milestones M0 to M70 are complete. Each has a live end-to-end gate on a kind cluster, or on a GKE, OpenShift or OKD lane where kind cannot run it ([docs/lanes/live-gke-lanes.md](../lanes/live-gke-lanes.md)). Next come a first release, the efficiency findings on real GPU nodes, and `v1` of the API. What waits on an upstream is listed with the event it waits for ([docs/roadmap/deferred.md](../roadmap/deferred.md)). The project is pre-production: its security policy says not to run it in production yet.

**Contributing guide / Code of Conduct / maintainers file / security policy.**
- https://github.com/intutic/agent-idp/blob/main/CONTRIBUTING.md
- https://github.com/intutic/agent-idp/blob/main/CODE_OF_CONDUCT.md
- https://github.com/intutic/agent-idp/blob/main/MAINTAINERS.md
- https://github.com/intutic/agent-idp/blob/main/SECURITY.md

**Adopters.** None yet (the field is optional).

**Standard or specification?** Partly. The [Agent Runtime Contract](../spec/agent-runtime-contract.md) (v0.6.1) is a platform-neutral specification of how an agent platform runs a harness: A2A v1.0 and v0.3, environment-only configuration, bound MCP and UTCP tools, and session attribution. It has a conformance checker (`cmd/agent-conformance`, also a single dependency-free file) that every built-in harness passes in CI, and a Go SDK (`sdk/go/arc`). It has been proposed to kagent, agent-sandbox and agentgateway ([docs/rfcs/](../rfcs/)).

**Business product or service to project separation.** _For the maintainers to complete._ The facts a reviewer will find: the maintainer works for Intutic AI, whose product, [Intutic](https://github.com/intutic/intutic), is an open-core governance layer for coding agents. It is one optional guardrail provider here (`provider: intutic-proxy`, [intutic.md](../guides/intutic.md)), used only by agents whose policy names it, next to the built-in guardrails, Presidio and NeMo Guardrails. Say who decides on each, and whether the provider stays in this repository.

**Dependency on paid services.** None is needed to build, test or run the project. CI uses GitHub's free runners for public repositories. Checks that need a real GPU use one rented by the hour when a change calls for it, with no standing cost.

### Cloud native context

**Why CNCF?** Agents are becoming a workload class on Kubernetes the way batch and machine learning did, and the pieces they need already live here: Kubernetes, SPIFFE/SPIRE, OpenTelemetry, Argo, KubeRay, Open Cluster Management, External Secrets, and since 2026 Agent Substrate, gVisor and llm-d. Agent-IDP composes them into one governed control plane rather than building new engines. A vendor-neutral home keeps that composition neutral as well.

**Benefit to the landscape.** A declarative, vendor-neutral answer to agent governance on Kubernetes, and a shared runtime contract that lets any agent framework run on any conforming platform.

**Cloud native fit.** Operator pattern and CRDs throughout, server-side apply, admission webhooks, CEL validation, workload identity (SPIFFE), OpenTelemetry-based metering, and multi-cluster placement (Open Cluster Management, Karmada).

**Cloud native integration.** It integrates with these without forking them; levels are from the CNCF landscape, 26 December 2026.
- **Graduated:** Argo (Workflows, Events), SPIRE, OpenTelemetry, KEDA, Kyverno, Karmada, Kubeflow (Pipelines), KubeVirt.
- **Incubating:** Open Cluster Management, Volcano, OpenCost.
- **Sandbox:** kagent, Agent Substrate, gVisor, llm-d, KubeRay, KAITO, KAI Scheduler, OpenRL, Dex, External Secrets.
- **Kubernetes SIGs:** agent-sandbox, Gateway API and its Inference Extension, Kueue.
- **Elsewhere:** agentgateway, MCP and A2A; Kata Containers, vLLM, SGLang, AIBrix, vCluster and LiteLLM.

**Cloud native overlap.**
- **CAIPE** is the closest: an agent platform with its own agent builder, chat interface, knowledge base and access control, for people who use agents. Agent-IDP has no agent builder. It is a Kubernetes API for the platform team underneath: it runs agents that others built, on any framework, and adds sandboxing, admission policy, metering, model serving and placement across clusters. A CAIPE agent could run as a `ManagedAgent`.
- **kagent** runs agents too, as one runtime. Agent-IDP runs kagent agents alongside others, and adds governance, metering and placement.
- **Agent Substrate** and **agent-sandbox** isolate agent execution. Agent-IDP uses both.
- **Kubeflow** and **KServe** focus on training and serving models, not on agents.

**Similar projects.** CAIPE, kagent, Kagenti, and commercial agent platforms.

**Landscape.** No. Proposed category: AI / agent platforms.

**LFX Insights.** No.

### CNCF policies

**Trademark and accounts / IP policy.** Two checkboxes, both a maintainer decision. The IP policy also puts documentation under CC-BY-4.0 on acceptance.

**Project naming.** A checkbox: the name uses no existing trademark. A maintainer decision, after a trademark search.

**Does the name use "kube", "k8s" or another project's prefix or suffix?** N/A.

**Will the project require a license exception?** N/A. The project is Apache-2.0.

**Dependencies outside the allowlist.** From the scan of 2026-11-13, extended on 2026-11-15 and 2026-11-16 ([license-scan.md](license-scan.md)): go-licenses over the Go modules, and a syft SBOM of every image the project would publish. It is checked against the allowlist as of 2026-12-07, which added Unicode-3.0 and CDLA-Permissive-2.0.

- **The project's own code: all allowlisted.** 222 Go packages: Apache-2.0, BSD-3-Clause, MIT, MIT-0, ISC and BSD-2-Clause.
- **Third-party material in the repository:** upstream CRDs, kagent's protos and Agent Substrate's proto, all Apache-2.0 ([NOTICE](../../NOTICE)).
- **52 transitive packages (41 names), in 23 optional images,** are outside it. They are what third-party agent frameworks and CLIs install in their own harness images: MPL-2.0 (tqdm, orjson, pathspec and others), LGPL (func-timeout, setuptools' vendored autocommand), the Unlicense, BlueOak-1.0.0, CNRI-Python (regex) and CC0-1.0. Only a CNCF project can file an exception request, so these go in on acceptance. An image whose request is refused becomes build-it-yourself, like the eight below.
- **Under a blanket exception:** certifi (MPL-2.0) and sharp's libvips (LGPL).
- **Never published:** eight harness images that the adopter builds, their classes off by default: Claude Code, Cursor, Copilot and Antigravity (proprietary CLIs), n8n (Sustainable Use License), Open WebUI (BSD-3-Clause plus a branding clause), SWE-agent (GPL-3.0 `bashlex`) and Cline (SAP's proprietary `@sap/xssec` and `@sap/xsenv`).
- **Installed by the chart from their publishers:** LiteLLM (MIT outside its `enterprise/` directory, which the chart does not enable), Dex, Milvus and the OpenTelemetry Collector (Apache-2.0), Presidio and rclone (MIT), Postgres and pgvector (PostgreSQL License). MinIO (AGPL-3.0) is off by default.

**Domain Technical Review.** Not started (the field is optional). Presenting to the TAG that covers AI workloads before filing would help.

### Contacts and additional information

**Application contacts / signatory.** _For the maintainers to complete._

**CNCF contacts.** None (optional).

**Additional information.** The project began on 16 August 2026, and its repository was created on GitHub on 20 September 2026.
