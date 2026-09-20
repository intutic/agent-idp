# RFC drafts

Issue texts proposing Agent-IDP's work upstream. **Drafts only — not posted.** Each is written to be pasted as a GitHub issue on the named project after review; edit freely.

| File | Project | Asks for |
|---|---|---|
| [kagent-agent-runtime-contract.md](kagent-agent-runtime-contract.md) | kagent-dev/kagent | A documented BYO-agent contract (the Agent Runtime Contract), plus session-header forwarding to the model |
| [agent-sandbox-runtime-contract.md](agent-sandbox-runtime-contract.md) | kubernetes-sigs/agent-sandbox | A runtime contract for what runs inside a Sandbox, as the API/runtime seam on its roadmap |
| [agentgateway-agent-card-source.md](agentgateway-agent-card-source.md) | agentgateway/agentgateway | A first-class way to serve a platform-managed agent card, and a standard governance extension for it |

All three point at the same spec, [docs/spec/agent-runtime-contract.md](../spec/agent-runtime-contract.md), and at its executable checker, `cmd/agent-conformance`.
