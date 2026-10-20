# Decisions for the maintainers

The code side of the AOS buildout's section 05 is done. What is left in that section is not
code: each item below is one decision for the maintainers. For each, this page says what the
decision takes, what it costs, and what is already prepared. Nothing here has been done on
anyone's behalf; every item needs a yes first.

Prepared 2026-10-20.

## 1. Make the repository public

**What it takes:** flip `intutic/agent-idp` from private to public. Moving it to a neutral organization, which the
Sandbox application (item 2) needs, can happen at the same time or later.

**What it costs:** it can't be undone in any meaningful way. Clones, forks and caches outlive a
flip back to private. Everything in the history becomes readable, not just the current tree.

**Pre-publication check, run 2026-10-20 (read-only):**

| Check | Result |
|---|---|
| LICENSE | present: Apache-2.0, canonical text |
| NOTICE | **missing.** Apache-2.0 does not require one, but CNCF projects conventionally ship one (copyright line plus third-party attributions) |
| CODEOWNERS | **missing.** With one maintainer it would name one person; add it when a second maintainer joins, or now to make review routing explicit |
| SECURITY.md | present: GitHub private vulnerability reporting |
| MAINTAINERS.md, CONTRIBUTING.md, CODE_OF_CONDUCT.md | present |
| Credentials in history | A pattern scan of every commit as of 2026-10-20 (AWS, GitHub, Slack, Anthropic, OpenAI and Google key shapes; PEM private keys; kubeconfig, `.env`, `.pem`, `.key` and credential-file names) finds only DLP test fixtures: AWS's documented example key `AKIAIOSFODNN7EXAMPLE`, and obvious fakes such as `AKIAABCDEFGHIJKLMNOP` and `-----BEGIN RSA PRIVATE KEY-----\nMII...`. This is not a full scanner: run `gitleaks detect` (or GitHub's secret scanning, which turns on with public visibility) before the flip. |
| Infrastructure names in history | The GCP project ID of the live GKE lanes appears in three commits from 2026-09-20 (`docs/lanes/live-gke-lanes.md` and `hack/fleet/bootstrap-fleet-gke.sh`). `3ed7c74` removed it from the tree. A project ID is not a credential, but it names the account. Either accept that, or rewrite history before the flip. A rewrite changes every later commit hash, so do it before anyone else has a clone. |
| The `intutic-staging` cluster name | named in `hack/kind/bootstrap.sh`'s guard against targeting it. Same choice as the project ID. |
| Open Dependabot alerts | none after `af6ee2d` (source-map-js); GitHub re-scans on push |

**What's ready:** every file the CNCF form asks for, except NOTICE and CODEOWNERS. Also ready:
the module-rename runbook for the move to a neutral organization
([docs/migration/module-rename.md](../migration/module-rename.md)), and RFC texts written to
stand alone either way.

## 2. File the CNCF Sandbox application

**What it takes:** a GitHub issue on [cncf/sandbox](https://github.com/cncf/sandbox) from its
`application.yml` form. The answers are drafted in
[cncf-sandbox-application.md](cncf-sandbox-application.md), refreshed 2026-10-20. Before filing,
the maintainers still have to provide:
- the business-separation statement;
- the contacts and the signatory;
- the trademark and account donation;
- the IP-policy checkboxes;
- the org and repository URLs.

**What it costs:**
- a public repository, so item 1 comes first;
- a license scan of `go.mod` and every image the chart installs, which hasn't been run;
- above all, a second maintainer from another organization. A single-maintainer project is a
  standing objection, and the TOC can also read the project as "an operator enabling other
  projects". The draft argues against that reading, with a fallback: propose the Agent Runtime
  Contract alone as a specification.

**What's ready:** the drafted answers; LICENSE, MAINTAINERS, CONTRIBUTING, CODE_OF_CONDUCT and
SECURITY; a roadmap with checkable triggers ([docs/roadmap/deferred.md](../roadmap/deferred.md)).

## 3. Join the Kubernetes AI Conformance effort

**What it takes:** the former WG AI Conformance became a SIG Architecture subproject in
February 2026. Joining means:
- the sig-architecture mailing list, which carries its invites;
- the biweekly AI Conformance meeting (Thursdays, 10:00 PT, on the SIG Architecture calendar);
- `#sig-architecture` on Kubernetes Slack;
- the checklist repository (`kubernetes-sigs/ai-conformance`, formerly `wg-ai-conformance`).

**What it costs:** a standing biweekly hour. Agent-IDP cannot be certified itself: the program
certifies Kubernetes platforms, and Agent-IDP is an add-on that runs on one. What it can bring
is an agent-workload perspective on the checklist, and evidence from its own gates.

**What's ready:** [the self-assessment](../conformance/k8s-ai-conformance-self-assessment.md),
row by row against the 1.37 checklist, each row backed by an e2e spec (`make ai-conformance`).

## 4. Post the RFC follow-ups

**What it takes:** a comment on each upstream issue. Status as of 2026-10-20
([docs/rfcs/README.md](../rfcs/README.md)):

| Issue | Status | Prepared |
|---|---|---|
| kagent-dev/kagent#2884 | open, no maintainer reply since our 2026-09-24 follow-up | nothing new to send until they reply |
| kubernetes-sigs/agent-sandbox#1728 | triaged `priority/awaiting-more-evidence` | [followups/agent-sandbox-1728-evidence.md](../rfcs/followups/agent-sandbox-1728-evidence.md): the evidence the label asks for, written to stand alone |
| agentgateway/agentgateway#3587 | open, no comments; agentgateway 1.6.0's release notes list no agent-card source | nothing new to send |

**What it costs:** little, but a comment speaks for the project, so each one is posted only on
the maintainers' go-ahead, per issue.
