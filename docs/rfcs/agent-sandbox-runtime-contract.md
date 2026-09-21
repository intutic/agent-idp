**Title:** Proposal: a runtime contract for agent processes inside a Sandbox

### Summary

agent-sandbox gives an agent an isolated, lifecycle-managed execution environment. Your roadmap calls for decoupling the Sandbox API from the runtime running inside it. We'd like to offer a concrete candidate for the agent-facing half of that seam: a short runtime contract extracted from a Kubernetes control plane that runs sandboxed agents on agent-sandbox v0.5 (`Sandbox`, `SandboxTemplate`, `SandboxWarmPool`, `SandboxClaim`). It is reproduced in full below rather than linked, so it can be judged here.

### The contract, in full

**Discovery**
1. `GET /.well-known/agent-card.json` returns `200` with a JSON object.
2. The card carries `name`, `description`, `version`, `skills`.
3. The card advertises the address clients should invoke (`url`, or `supportedInterfaces[].url`); when the platform supplies a public address, it must be among them.
4. The card should carry `protocolVersion` and `defaultInputModes`/`defaultOutputModes`.

**Invocation**
5. `POST /` with JSON-RPC 2.0 `message/send` returns a JSON-RPC 2.0 response echoing the request `id`, with `result` on success.
6. `result` is an A2A Message (`role: agent`, a `text` part) or a Task whose artifacts or history carry the text.
7. Unknown method returns `-32601`; 8. malformed request returns `-32700`.

### What that means in practice

- **How the process is reached:** A2A JSON-RPC on one port, plus a discovery document that doubles as the readiness probe.
- **How the process is configured:** environment variables only — model base URL, model, system message, public URL, and tool URLs/credentials. No platform-specific files, sidecars, or API credentials, so a warm-pool Sandbox can be claimed and configured without image changes.
- **What it must tolerate:** default-deny network policy with egress only to the configured model and tool addresses, which is how we run every sandbox (a guardrail sidecar fronts the model address).

### Why it fits agent-sandbox

- A warm pool only helps if any claim can run any conforming agent. Env-only configuration and a readiness probe that doesn't depend on the model make pre-warmed Sandboxes interchangeable.
- The contract is independent of RuntimeClass, so it holds whether the Sandbox runs `gvisor`, `kata`, `firecracker`, or `runc`.

### Evidence

Our e2e suite runs two sandboxed reference harnesses (Go and Python) through agent-sandbox on kind and checks every requirement above with an executable checker; both pass. Happy to paste the checker or a reproduction here if that's useful.

### Questions for maintainers

- Is a runtime contract like this in scope for agent-sandbox's API/runtime decoupling work, or better kept outside the project and referenced?
- Would a `SandboxTemplate` field declaring "speaks contract vX" be useful, or should conformance stay out of the API?
