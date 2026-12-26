# RFC drafts

Issue texts proposing this project's work upstream.

**All three are written to STAND ALONE**: every requirement, reproduction and piece of
evidence is inline, and nothing links back to this repository. That is deliberate. The
repository was private when they were filed, so a link would have been a 404 for the maintainer
reading the issue — and the one upstream issue we have filed
([kaito-project/kaito#2365](https://github.com/kaito-project/kaito/issues/2365)) drew a fix
PR within a day precisely because it was self-contained: the reproduction, the pod env dump
and the log line were all in the issue body. Keep them that way now that the
repository is public; a maintainer should never have to leave the issue to judge it.

| File | Project | Asks for | Status |
|---|---|---|---|
| [kagent-agent-runtime-contract.md](kagent-agent-runtime-contract.md) | kagent-dev/kagent | Document the BYO agent contract kagent already relies on; forward a session identifier to the model | **filed:** [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884) |
| [agent-sandbox-runtime-contract.md](agent-sandbox-runtime-contract.md) | kubernetes-sigs/agent-sandbox | A runtime contract for what runs inside a Sandbox, as the API/runtime seam on its roadmap | **filed:** [agent-sandbox#1728](https://github.com/kubernetes-sigs/agent-sandbox/issues/1728) |
| [agentgateway-agent-card-source.md](agentgateway-agent-card-source.md) | agentgateway/agentgateway | A first-class way to serve a platform-managed agent card, plus a shared governance extension | **filed:** [agentgateway#3587](https://github.com/agentgateway/agentgateway/issues/3587) |

Update the Status column with the issue URL when one is filed, and record the outcome when
it closes — that is the whole tracking mechanism; there is no other list.

## Filed

| Issue | Project | Outcome |
|---|---|---|
| [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884) | kagent-dev/kagent | Document the BYO contract; forward a session id to the model (blocks per-session cost attribution). Filed 2026-09-21. Follow-up 2026-09-22 with the v1.0.0-alpha1 mapping: their `Harness.byo` CRD calls the contract "private", and two things have no v1 home (per-template BYO config, replicas). Follow-up 2026-09-24 ([comment](https://github.com/kagent-dev/kagent/issues/2884#issuecomment-5806831128)) after running 1.0.0-alpha2 live: the BYO contract as compiled, per-template env, plain-HTTP credential injection confirmed, WorkerPool per template namespace, `replicas` → WorkerPool sizing, declarative `AgentInstance` creation, and the two client traps (instance owns `context_id`; unary `SendMessage` returns an empty Task). Re-checked 2026-11-09: open, no maintainer reply, no labels. |
| [agent-sandbox#1728](https://github.com/kubernetes-sigs/agent-sandbox/issues/1728) | kubernetes-sigs/agent-sandbox | The runtime contract as the agent-facing half of the API/runtime seam on their roadmap. Filed 2026-09-21. Triaged `kind/feature`, `priority/awaiting-more-evidence`. Follow-up posted 2026-10-20 ([comment](https://github.com/kubernetes-sigs/agent-sandbox/issues/1728#issuecomment-6306718912)) with the evidence the label asks for: 12 conforming harness images, the three v0.2 additions, real gVisor, and the port-forward finding, re-run on agent-sandbox v1.0.5 (text: [followups/agent-sandbox-1728-evidence.md](followups/agent-sandbox-1728-evidence.md)). Re-checked 2026-11-09: no reply since, labels unchanged. |
| [agentgateway#3587](https://github.com/agentgateway/agentgateway/issues/3587) | agentgateway/agentgateway | A card source for A2A backends (we use an ext_proc workaround today) and a shared A2A governance extension. Filed 2026-09-21. Re-checked 2026-11-09: open, no comments, no labels (agentgateway 1.7.0's release notes, like 1.6.0's, list no agent-card source, so the ext_proc workaround stays). |
| [#2365](https://github.com/kaito-project/kaito/issues/2365) | kaito-project/kaito | RAGEngine silently ignores `spec.embedding.remote`. Drew #2366 the next day, which found a deeper cause (controller/service env-name mismatch, affecting the local path too). Re-checked 2026-11-09: #2365 open with no maintainer activity; #2366 returns 404 (removed from GitHub, last seen updated 2026-10-13, never merged); v0.13.0 (2026-10-24) still has the env-name mismatch. Our side: the kaito-rag provider was built on 2026-09-25 pinned to the one embedder KAITO really loads (bge-small); the allowlist widens when a release fixes both paths (docs/roadmap/deferred.md). |

## Not yet proposed

| Venue | What | Status |
|---|---|---|
| AAIF (Agentic AI Foundation), as a body | The Agent Runtime Contract, as the architecture note's move 4 asks ("through agent-sandbox and the AAIF") | **Drafted 2026-10-20**, not filed: [aaif-agent-runtime-contract-proposal.md](aaif-agent-runtime-contract-proposal.md). AAIF's route is a project proposal (an issue form on aaif/project-proposals, reviewed by its Technical Committee), at the Sandbox stage. Filing needs a public repository holding the contract on its own, a trademark transfer to the Linux Foundation, and a signatory. See [maintainer-decisions.md](../ecosystem/maintainer-decisions.md) item 5. |

## How these are tracked

This file is the tracker; there is no other list. Re-read each filed issue (read-only:
`gh issue view <n> -R <repo> --comments`) at every milestone exit, and at least weekly while
one awaits a reply. Record the date and what changed in its Outcome cell. When a maintainer
replies, draft the answer from [followups/](followups/), and post it only on the maintainers'
go-ahead. Last re-checked: 2026-11-09 (no maintainer reply on any of the three).

Follow-up material — the checker, the harnesses, what to send when — is prepared in
[followups/](followups/), because every one of these issues ends by offering it and the
window between "yes please" and a maintainer moving on is short.

All three drafts are now filed. The kagent one went first deliberately, to learn from a
reply before committing the others — but the wait was dropped on reflection: these are three
unrelated communities (kagent, a Kubernetes SIG, and an AAIF project), so a lesson from one
would not have transferred to the others anyway. Sequencing is worth it within a project,
not across projects that share no maintainers.
