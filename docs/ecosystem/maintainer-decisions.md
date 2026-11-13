# Decisions for the maintainers

The code side of the AOS buildout's section 05 is done. What is left in that section is not
code: each item below is one decision for the maintainers. For each, this page says what the
decision takes, what it costs, and what is already prepared. Nothing here has been done on
anyone's behalf; every item needs a yes first.

Prepared 2026-10-20; the pre-publication checks re-run 2026-11-13.

## 1. Make the repository public

**What it takes:** flip `intutic/agent-idp` from private to public. Moving it to a neutral organization, which the
Sandbox application (item 2) needs, can happen at the same time or later.

**What it costs:** it can't be undone in any meaningful way. Clones, forks and caches outlive a
flip back to private. Everything in the history becomes readable, not just the current tree.

**Pre-publication check, 2026-10-20.** The repository stays private until the maintainers decide
otherwise; everything below was done or checked on that date.

| Check | Result |
|---|---|
| LICENSE | present: Apache-2.0, canonical text |
| NOTICE | present: the copyright line and the third-party material in the repository (upstream CRDs under `test/crds/external/`, kagent's protos under `third_party/`), all Apache-2.0. None of those upstreams ships a NOTICE of its own. |
| CODEOWNERS | present: `.github/CODEOWNERS` names `@ishangupta-ds`, the one maintainer in MAINTAINERS.md; add each new maintainer there too |
| SECURITY.md | present: GitHub private vulnerability reporting |
| MAINTAINERS.md, CONTRIBUTING.md, CODE_OF_CONDUCT.md | present |
| Credentials in history | gitleaks 8.30.1, re-run 2026-11-13 over all 308 commits on every local ref: 39 findings, every one a test fixture (the 2026-10-20 run, over 185 commits and the PR refs, found 53, likewise fixtures). They are AWS's documented example key `AKIAIOSFODNN7EXAMPLE`, alphabet-sequence keys (`AKIAABCDEFGHIJKLMNOP`, `glpat-ABCDEFGHIJKLMNOPQRST`, `sk-ZYXW…`), JWTs whose signature decodes to `signature`, and strings such as `placeholder-not-real`. No real credential. GitHub's secret scanning turns on with public visibility as a second check. |
| GCP project ID in history | **Rewritten 2026-10-20.** `git filter-repo --replace-text` replaced it with `example-gcp-project` in every commit on `main`, which was then force-pushed. The final tree was byte-identical before and after, and 113 commits from 2026-09-20 on got new hashes. Hash references in docs were remapped. The old history is in a local bundle outside the repository (`~/agent-idp-history-backup-2026-10-20.bundle`), with filter-repo's old-to-new commit map beside it. A second rewrite on 2026-10-25 removed a 64 MB binary committed by mistake. The current tree has no project ID, local path or internal host name (checked 2026-11-13). |
| Author emails | `main` has one author address throughout (ishangupta.ds@gmail.com, also in every Signed-off-by line). The older `ishangupta-dvible@example.com` survives only in pull-request refs (below). |
| **Still on GitHub: pull-request refs** (re-checked 2026-11-13: PRs #1–#10 still carry them) | GitHub keeps `refs/pull/<n>/head` forever, and no push can rewrite it. PRs #1, #8, #9 and #10 still point at commits carrying the project ID, and PRs #1 to #9 at commits with the old author address. Their pages show those commits to anyone who can read the repository. **Before going public:** open a GitHub Support request ("remove sensitive data from a repository": [support.github.com](https://support.github.com/contact)), name repository `intutic/agent-idp`, PRs #1 to #10, and the two strings, and ask them to dereference the PR refs and purge cached views. Then check that a PR's Commits tab no longer opens those commits. |
| The `intutic-staging` cluster name | kept on purpose (decided 2026-10-20). It names a cluster in the `intutic` organization, which the repository path already names, and `hack/kind/bootstrap.sh` uses it to refuse to target that cluster. |
| Open Dependabot alerts | none after `6f15fed` (source-map-js); GitHub re-scans on push |

**What's ready:** every file the CNCF form asks for, NOTICE and CODEOWNERS included. What's left
before the flip is the GitHub Support request above. Also ready:
the module-rename runbook for the move to a neutral organization
([docs/migration/module-rename.md](../migration/module-rename.md)), and RFC texts written to
stand alone either way.

## 2. File the CNCF Sandbox application

**What it takes:** a GitHub issue on [cncf/sandbox](https://github.com/cncf/sandbox) from its
`application.yml` form. The answers are drafted in
[cncf-sandbox-application.md](cncf-sandbox-application.md), refreshed 2026-11-13. Before filing,
the maintainers still have to provide:
- the business-separation statement (MAINTAINERS.md now names Intutic AI, so the form will ask);
- the contacts and the signatory;
- the trademark and account donation;
- the IP-policy checkboxes;
- the org and repository URLs.

**What it costs:**
- a public repository, so item 1 comes first;
- ~~re-running the license scan~~: re-run 2026-11-13 over all 9 Go modules and every image the project publishes ([license-scan.md](license-scan.md)).
  - Go is all allowlisted.
  - Open WebUI, SWE-agent (GPL-3.0 `bashlex`) and Cline (SAP's proprietary packages) now ship unpublished, like Claude Code.
  - A proprietary package left the OpenHands image, and Node.js's bundled npm left every image.
  - **Still open:** 71 transitive packages (61 names) in 22 images under non-allowlisted licences, mostly MPL-2.0, Unlicense and BlueOak. For each, request a CNCF exception or ship that image unpublished. The scan doc's appendix lists them by image;
- ~~deciding the two license items the scan (2026-10-20) found~~: decided 2026-10-23. MinIO is off by default, with a bring-your-own `objectStore` and rclone in place of `mc`; Claude Code is build-it-yourself, never published. See [the draft's license answer](cncf-sandbox-application.md);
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
| kubernetes-sigs/agent-sandbox#1728 | triaged `priority/awaiting-more-evidence`; **follow-up posted 2026-10-20** ([comment](https://github.com/kubernetes-sigs/agent-sandbox/issues/1728#issuecomment-6306718912)), at the user's request | done; see [docs/rfcs/README.md](../rfcs/README.md) |
| agentgateway/agentgateway#3587 | open, no comments; agentgateway 1.6.0's release notes list no agent-card source | nothing new to send |

**What it costs:** little, but a comment speaks for the project, so each one is posted only on
the maintainers' go-ahead, per issue.

## 5. Propose the runtime contract to AAIF itself

**What it takes:** the architecture note's move 4 says to propose the Agent Runtime Contract
"through agent-sandbox and the AAIF". It has gone to agent-sandbox (#1728), and to agentgateway
(#3587), which is one AAIF project, but not to AAIF as a body.

AAIF takes proposals as projects: an issue on
[aaif/project-proposals](https://github.com/aaif/project-proposals) from its form, reviewed by the
Technical Committee and confirmed by the Governing Board at a lifecycle stage. The Sandbox stage
needs:
- a permissive license and a working implementation (met);
- one active maintainer with written intent to grow (met, once written down);
- a 1–2 page thesis (drafted).

The application is drafted in full in
[docs/rfcs/aaif-agent-runtime-contract-proposal.md](../rfcs/aaif-agent-runtime-contract-proposal.md).

**What filing costs:**
- a **public repository** holding the contract alone (spec, checker, Go SDK, Python adapter), split
  out of this one with its history;
- a **trademark and account transfer** to the Linux Foundation, plus adopting an LF technical charter;
- **contacts and a signatory** for the contribution agreement.

These follow from item 1: nothing can be filed while the repository is private. The proposal itself
should say plainly that no runtime project has replied yet, rather than overstate interest.
