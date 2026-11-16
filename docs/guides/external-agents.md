# Register an agent that runs elsewhere

An A2A agent that runs off the platform (a partner's agent, a SaaS agent, one in another cluster)
can be registered as a `ManagedAgent` with `harness.type: External`. The platform runs nothing for
it. The gateway fronts the agent's own URL, and the agent gets what the gateway gives every agent:

- Callers authenticate with the same JWT as any other agent (`agentgateway.inboundAuth`).
- Each conversation belongs to the caller who opened it.
- Guardrails apply to the agent's requests and replies.
- Every call is metered.
- The agent has an AgentCard and a risk score.

Agents in other systems call it at the same address as any agent:
`http://agentidp-gateway.<release-namespace>.svc.cluster.local/a2a/<namespace>/<agent>/`.

## 1. Register it

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: partner-qa, namespace: my-team}
spec:
  harness:
    type: External
    external:
      url: https://agents.partner.example/qa/       # its A2A JSON-RPC endpoint; https only
      auth:
        bearerTokenSecretRef: {name: partner-qa-token, key: token}   # sent as Authorization: Bearer
        clientCertificateSecretRef: {name: partner-qa-client}        # optional mTLS (tls.crt, tls.key)
      tls:
        caSecretRef: {name: partner-qa-ca}            # optional; its ca.crt replaces the system roots
        sni: agents.partner.example                   # optional, when it differs from the URL's host
      residency: EU                                   # where it runs: US, EU, PRC or RU
```

The Secrets live in the agent's namespace. A cert-manager Certificate's Secret already carries
`ca.crt`. Admission refuses an External agent:

- that sets an image, command, args, env or `systemMessage` (nothing runs);
- with a sandbox, tools or a placement (it brings its own);
- whose residency the agent's Tenant does not allow (see below);
- when the installation has no gateway.

An agent cannot change to or from `External` after creation; delete it and create it again.

### A client of the platform's models only

An application that calls the platform's models but takes no calls itself (Puter, a notebook
server, a CI job) is an External agent with no `url`: `external: {}` and a `spec.model` (section 7).
It gets a budgeted key and nothing else: no gateway route, no card, and `Ready` without
`GatewayReady`, which reports `NoA2AEndpoint`. Admission refuses one without `spec.model`.

Guardrails have no requests or replies to scan at the gateway, so `GuardrailReady` reports
`NoA2AEndpoint` too, and `dlp` and `promptInjection` do not apply to its model calls. The budget
does. To govern its model calls, give it a GuardrailPolicy whose provider is `intutic-proxy`
([intutic.md](intutic.md)); its endpoint is then its own guardian (section 7). The `url`
can be neither added nor removed later; create the agent again.

```yaml
spec:
  harness: {type: External, external: {}}
  model: {backend: ExternalAPI, provider: openai, model: gpt-5-mini}
  guardrails: {costCeilingUSD: "20"}
```

[puter.md](puter.md) runs Puter this way.

Open the gateway's way to the agent in the chart values. The gateway's egress is default-deny like
every platform pod's:

```yaml
agentgateway:
  externalEgress:
  - {cidr: 203.0.113.0/24, ports: [443]}
```

The agent is `Ready` once the gateway has accepted its backend and routes, and has attached the
caller-authentication policy. `GatewayReady` is part of `Ready` here. For an agent the platform
runs, the gateway is only an overlay on its direct endpoint; here it is the only path. The
harness, sandbox and network conditions report `ExternalHarness`, and `GuardrailReady` reports
`EnforcedAtGateway`.

## 2. What reaches the agent

Each request is the caller's A2A JSON-RPC call, over TLS, with:

- the agent's own credential in `Authorization` (and its client certificate, with mTLS);
- its host as the `Host` header and as SNI;
- the path under its URL.

The caller's JWT and every `x-agentidp-*` header stay at the gateway. That covers both the
platform's session headers and any a caller sent itself.

The gateway forwards as is. It translates nothing for an agent it does not run, so the platform's
card for the agent advertises exactly the A2A versions the agent's own card does.

## 3. Its card

The operator reads the agent's own card from `<url>.well-known/agent-card.json`, with the same
TLS and credential the gateway uses. It reads it again every 10 minutes, and at once when the
ManagedAgent changes. The platform's AgentCard keeps what it read in `status.remote`:

- the skills;
- the A2A versions it advertises;
- whether it streams.

`RemoteCardFetched` says whether the last read worked. A failed read keeps the last good card.

The card the gateway serves anonymously at `.well-known/agent-card.json` carries those skills at
the gateway's address. The agent's own URL never appears in it.

The risk score adds `runs off the platform (+15)`. It also counts the agent as not sandboxed and
its egress as open, because the platform cannot see either.

## 4. Guardrails

The agent's GuardrailPolicy (the namespace's `default-guardrails` unless `guardrails.policyRef`
says otherwise) is applied at the gateway. It covers requests on their way out and replies on
their way back. A blocked request never leaves the platform. The agent's own model and tool calls
happen elsewhere and are outside the platform's view. Admission warns about this.

## 5. Residency

`external.residency` is where the agent runs and keeps what it is sent. If the agent's Tenant has
a residency, the agent must declare a residency that matches it:

- an agent that declares none cannot be verified, and is refused;
- `in-cluster` is never satisfied by an agent that runs elsewhere.

Admission enforces this. So does the gateway at runtime. If the Tenant's residency changes, the
route stops forwarding (`GatewayReady: False/ResidencyDenied`) until the two agree again.

## 6. Metering

The gateway counts every A2A send it forwards to any agent, External or not, as one `a2a_calls`
usage event. It appears on the agent's AgentSessions (`status.usage.a2aCalls`), in the platform
API's usage, and in billing exports, like the other meters.

## 7. The platform's model, optionally

An External agent brings its own model, so `spec.model` is optional. Set one, and the platform
issues the agent a virtual key for its model router:

- the key is scoped to that model;
- its budget is `guardrails.costCeilingUSD`;
- provider policy and residency apply to it as to any agent.

```yaml
spec:
  model: {backend: ExternalAPI, provider: openai, model: gpt-5-mini}
  guardrails: {costCeilingUSD: "20"}
```

`status.modelAccess` says where to call and which Secret holds the key (`api-key`):

```yaml
status:
  modelAccess:
    baseURL: http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/v1
    apiKeySecret: ma-my-team-partner-qa
```

The agent's owner hands the key to the agent. The agent calls the OpenAI-compatible API under
`/llm/v1` on the gateway (on its external address, for an agent outside the cluster) with
`Authorization: Bearer <key>`.

- Only the router's `/v1` inference API is routed. Its admin API is not.
- The key is the credential on this route, because an OpenAI-compatible client sends only one.
- Spend is metered to the agent.
- Once spend reaches the budget, calls are refused: LiteLLM answers `budget_exceeded` with 422 (429 before LiteLLM v1.104).
- The key is revoked when the agent is deleted, its model removed, or its policy denies it.
- Only External agents get a key. An agent the platform runs calls its model through its guardian,
  which holds the key so the sandbox never does; see the "Not building" table in
  [deferred.md](../roadmap/deferred.md).
