# RFC drafts

Issue texts proposing this project's work upstream.

**All three are written to STAND ALONE**: every requirement, reproduction and piece of
evidence is inline, and nothing links back to this repository. That is deliberate. This
repository is private, so a link would be a 404 for the maintainer reading the issue — and
the one upstream issue we have filed
([kaito-project/kaito#2365](https://github.com/kaito-project/kaito/issues/2365)) drew a fix
PR within a day precisely because it was self-contained: the reproduction, the pod env dump
and the log line were all in the issue body. Keep them that way even after this repository
goes public; a maintainer should never have to leave the issue to judge it.

| File | Project | Asks for | Status |
|---|---|---|---|
| [kagent-agent-runtime-contract.md](kagent-agent-runtime-contract.md) | kagent-dev/kagent | Document the BYO agent contract kagent already relies on; forward a session identifier to the model | **filed:** [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884) |
| [agent-sandbox-runtime-contract.md](agent-sandbox-runtime-contract.md) | kubernetes-sigs/agent-sandbox | A runtime contract for what runs inside a Sandbox, as the API/runtime seam on its roadmap | _not filed_ |
| [agentgateway-agent-card-source.md](agentgateway-agent-card-source.md) | agentgateway/agentgateway | A first-class way to serve a platform-managed agent card, plus a shared governance extension | _not filed_ |

Update the Status column with the issue URL when one is filed, and record the outcome when
it closes — that is the whole tracking mechanism; there is no other list.

## Filed

| Issue | Project | Outcome |
|---|---|---|
| [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884) | kagent-dev/kagent | Document the BYO contract; forward a session id to the model (blocks per-session cost attribution). Filed 2026-09-21, awaiting response. The other two drafts wait on this reply. |
| [#2365](https://github.com/kaito-project/kaito/issues/2365) | kaito-project/kaito | RAGEngine silently ignores `spec.embedding.remote`. Drew [#2366](https://github.com/kaito-project/kaito/pull/2366) the next day, which found a deeper cause (controller/service env-name mismatch, affecting the local path too). Open. |

The sequencing rule, learned from that one: file one, read the response, then file the next.
The reply teaches you how this community wants proposals framed, and that is worth more than
parallelism.
