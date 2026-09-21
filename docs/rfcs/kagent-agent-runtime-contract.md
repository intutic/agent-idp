**Title:** Proposal: document the BYO agent contract, and forward a session identifier to the model

**Status:** standalone — safe to post as-is. Deliberately self-contained: every requirement,
reproduction and piece of evidence is inline, so a maintainer can act on it without following
a link. (Written that way after the same approach got a fix PR on a KAITO issue within a day.)

---

### Summary

kagent runs "bring your own" agents (`Agent` with `type: BYO`) as long as the image serves A2A the way kagent expects. That expectation isn't written down anywhere we could find — we reverse-engineered it from kagent 0.9.x while building a Kubernetes control plane that runs kagent-routed, sandboxed and BYO agents behind one gateway.

Two asks: **document the contract**, and **forward a session identifier to the model**.

### 1. The BYO contract, as we found it

These are the requirements our harnesses had to satisfy before kagent would route to them. We'd be glad to see them in kagent's docs in any form; the numbering is only for reference here.

**Discovery**
1. `GET /.well-known/agent-card.json` returns `200` with a JSON object.
2. The card carries `name`, `description`, `version`, and `skills` (an array, possibly empty).
3. The card advertises the address clients should invoke — a top-level `url` (A2A v0.3) or `supportedInterfaces[].url` (A2A v1.0). **When something fronts the agent, this must be the externally reachable address, not the pod's.** This is the requirement that cost us the most time: a card advertising its own in-cluster address is silently unroutable from outside, and nothing reports an error.
4. The card should carry `protocolVersion` and `defaultInputModes`/`defaultOutputModes`.

**Invocation**
5. `POST /` with a JSON-RPC 2.0 `message/send` returns a JSON-RPC 2.0 response whose `id` echoes the request's, carrying `result` (not `error`) on success.
6. The `result` is an A2A Message (`"kind": "message"`, `"role": "agent"`, at least one `text` part) or an A2A Task (`"kind": "task"`) whose artifacts or history carry the agent's text.
7. An unknown method returns JSON-RPC error `-32601`.
8. A malformed request returns `-32700`.

Requirements 1–3 and 5–6 are the ones that actually gate interoperability; 4, 7 and 8 are quality-of-implementation.

### 2. Standardize how a BYO agent is configured

Today each platform invents its own environment for a BYO image. If kagent documented (or adopted) a small set of variables — model base URL, model name, system message, public URL, and per-tool URL/credential — one image could run under kagent and under any other platform that speaks the same contract, with no image changes. We're not attached to our names; we care that there is one set.

### 3. Forward a session identifier to the model

A Declarative agent's model calls currently carry no session identity. Anything metering model spend therefore cannot attribute cost per conversation for kagent-routed agents — only per agent. A single header forwarded from the A2A request to the model call (`x-session-id`, or whatever name kagent prefers) would close that gap.

This is the one we'd most like, and we're happy to implement it if you point us at the preferred place in the model client.

### Evidence

We run an end-to-end suite on kind against kagent 0.9.12. A Declarative kagent agent, a Go BYO harness and a Python BYO harness all satisfy every requirement above, through a gateway that rewrites discovery. We verify each requirement with an executable checker rather than by inspection, so the list above is machine-checked, not aspirational.

Happy to share the checker, the harnesses, or a reproduction in whatever form is useful — say the word and we'll paste it here.

### Questions for maintainers

- Would you accept a written BYO contract in kagent's docs? We'll open the PR if the shape above is close.
- Is there appetite for (3)? It's small, and it unblocks per-session cost attribution for every platform building on kagent.
- Is requirement 3 (the externally-reachable `url`) intentional and stable? We depend on it; it would be good to know it's a contract rather than an accident.
