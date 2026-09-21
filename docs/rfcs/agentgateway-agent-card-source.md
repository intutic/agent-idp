**Title:** Proposal: first-class support for platform-served agent cards, and a governance extension

### Summary

We run a Kubernetes control plane that puts every agent — kagent-routed, sandboxed, or BYO — behind agentgateway (v1.5, including its SPIFFE backend TLS). We keep a Kubernetes `AgentCard` resource per agent: ownership, policies, tools, memory, cost to date, and a risk score, refreshed from cluster state. We serve it as the agent's `/.well-known/agent-card.json` through the gateway, so discovery returns the governed view rather than whatever card the agent image ships.

We do that today with an ext_proc service that answers the card path with an immediate response. It works, but it's a workaround for something the gateway could do natively. We'd like to propose two things.

### 1. A card source for A2A backends

Let an `AgentgatewayBackend` of type `a2a` (or a policy on it) name where its agent card comes from — for example a ConfigMap key, a URL, or a Kubernetes resource and JSONPath — instead of always fetching it from the agent. The gateway already rewrites the card's URL for A2A backends; sourcing the whole card is a small step further. It would let any platform:

- publish a curated or signed card;
- keep discovery answering while an agent scales to zero;
- avoid running an ext_proc just for discovery.

### 2. A governance extension for A2A cards

A2A cards have `capabilities.extensions[]`. We publish governance data there under `https://agentidp.io/a2a/extensions/agent-card/v1`: owner, applicable policies, permissions summary, cost to date, risk score and its factors, and upstream dependencies. With A2A and agentgateway both now in the Agentic AI Foundation, this looks like a good time to agree a shared extension, rather than every platform inventing its own. We're happy to start that discussion here or in the A2A project, whichever maintainers prefer.

### Evidence

Our e2e suite serves the card through agentgateway for three harness types on kind, and checks it with an executable conformance tool. The served card carries both the A2A v0.3 shape (`url`, `protocolVersion`) and the v1.0 shape (`supportedInterfaces[]`). The ext_proc workaround and the extension schema are both small; happy to paste either here.
