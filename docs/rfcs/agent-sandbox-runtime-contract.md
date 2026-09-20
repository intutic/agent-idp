**Title:** Proposal: a runtime contract for agent processes inside a Sandbox

### Summary

agent-sandbox gives an agent an isolated, lifecycle-managed execution environment. Your roadmap calls for decoupling the Sandbox API from the runtime running inside it. We'd like to offer a concrete candidate for the agent-facing half of that seam: the [Agent Runtime Contract](https://github.com/ishangupta-ds/agent-idp/blob/main/docs/spec/agent-runtime-contract.md). It's a short spec, extracted from [Agent-IDP](https://github.com/ishangupta-ds/agent-idp), which runs sandboxed agents on agent-sandbox v0.5 (`Sandbox`, `SandboxTemplate`, `SandboxWarmPool`, `SandboxClaim`).

### What the contract covers

- **How the process is reached:** A2A JSON-RPC on one port, plus a discovery document that doubles as the readiness probe.
- **How the process is configured:** environment variables only — model base URL, model, system message, public URL, and tool URLs/credentials. No platform-specific files, sidecars, or API credentials, so a warm-pool Sandbox can be claimed and configured without image changes.
- **What it must tolerate:** default-deny network policy with egress only to the configured model and tool addresses, which is how Agent-IDP runs every sandbox (a guardrail sidecar fronts the model address).

### Why it fits agent-sandbox

- A warm pool only helps if any claim can run any conforming agent. Env-only configuration and a readiness probe that doesn't depend on the model make pre-warmed Sandboxes interchangeable.
- The contract is independent of RuntimeClass, so it holds whether the Sandbox runs `gvisor`, `kata`, `firecracker`, or `runc`.

### Evidence

Our e2e suite runs two sandboxed reference harnesses (Go and Python) through agent-sandbox and checks them with `cmd/agent-conformance`; both pass every requirement.

### Questions for maintainers

- Is a runtime contract like this in scope for agent-sandbox's API/runtime decoupling work, or better kept outside the project and referenced?
- Would a `SandboxTemplate` field declaring "speaks contract vX" be useful, or should conformance stay out of the API?
