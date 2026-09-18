**Title:** Proposal: document the BYO agent contract as a portable Agent Runtime Contract

### Summary

kagent runs "bring your own" agents (`Agent` with `type: BYO`) as long as the image serves A2A the way kagent expects. That expectation isn't written down: we reverse-engineered it from kagent 0.9.x while building [Agent-IDP](https://github.com/ishangupta-ds/agent-idp), a Kubernetes platform that runs kagent-routed, sandboxed, and BYO agents behind one gateway. We'd like to propose documenting it — and we've drafted that document as a small, platform-neutral spec with a conformance checker.

### What we're proposing

1. **Document the BYO contract** kagent already relies on:
   - `GET /.well-known/agent-card.json` for discovery and readiness, and `POST /` for JSON-RPC `message/send`;
   - that the card's `url` must be the externally reachable address when kagent fronts the agent.

   Our draft is the [Agent Runtime Contract](https://github.com/ishangupta-ds/agent-idp/blob/main/docs/spec/agent-runtime-contract.md); requirements ARC-1 to ARC-8 are the machine-checkable core.
2. **Standardize how a BYO agent is configured** — model base URL, model name, system message, public URL, and per-tool URL/credential — as environment variables. That lets one image run under kagent and under any other platform that speaks the contract.
3. **Forward a session identifier to the model** (`x-agentidp-session`, or a kagent-chosen name), so a platform metering model spend can attribute it per conversation. Today a Declarative agent's model calls carry no session identity, so per-session cost is impossible for kagent-routed agents.

### Evidence

`cmd/agent-conformance` runs every requirement against a live endpoint. In our e2e suite, a kagent 0.9.12 Declarative agent, a Go BYO harness, and a Python BYO harness all pass every MUST and every SHOULD, through agentgateway.

### Questions for maintainers

- Would you accept the contract as documentation of BYO agents (in kagent's docs, or linked from them)?
- Is there appetite for (3)? We're happy to contribute the change to kagent's model client if you point us at the preferred place.
