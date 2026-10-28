# Run a harness on a model its vendor hosts

Some agents can only use a model that their own vendor hosts, through the vendor's own protocol.
Anthropic, Devin and Cursor are in the vendor table today (`pkg/modelvendor`). The platform's model router
cannot sit in the middle of those calls. So for these agents, the agent's **egress gateway**
stands between the sandbox and the vendor instead:

- **The vendor's key stays out of the sandbox.** The sandbox holds a placeholder. The gateway
  replaces it with the real key on every request.
- **The gateway terminates the vendor's TLS.** It uses a certificate authority of the agent's
  own. The sandbox trusts that CA, and the CA can only vouch for the vendor's hosts: its X.509
  name constraints list them. The CA's key never leaves the gateway pod.
- **JSON requests go through the guardian's full pipeline:**
  - the kill switch and the breakers;
  - DLP on the request and on the answer;
  - approval holds;
  - decision logs.
- **Anything else is relayed as it flows, without inspection.** This covers gRPC, Connect,
  uploads, other non-JSON traffic, and a request with no JSON body whose answer streams, such as
  a server-sent event stream. The gateway still swaps the key, honors the kill switch and meters
  the traffic, but it does not read the content.
- **The key goes on in one of two ways.** For a vendor whose key headers are documented
  (Anthropic: `x-api-key`, `Authorization: Bearer`; Devin: `Authorization: Bearer`), the gateway
  sets them. For one whose are not
  (Cursor), the sandbox's key is a known placeholder, and the gateway replaces it wherever a
  request carries it: in any header, and in a JSON body.
- **Every request is metered** under the meters `vendor_requests` and `vendor_bytes`, under its
  AgentSession when the request names one (`x-agentidp-session`, which the gateway removes before
  the request leaves). The vendor counts and bills the tokens.

The sandbox's only way out is still the gateway. Hosts the policy does not allow are refused before
any TLS starts. Hosts the policy allows that are not the vendor's are passed through unopened.

## 1. Set it up

```yaml
apiVersion: v1
kind: Secret
metadata: {name: anthropic-key, namespace: my-team}
stringData: {api-key: sk-ant-...}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: coder, namespace: my-team}
spec:
  harness: {type: MyVendorHarness}               # a class whose capabilities.vendorModels lists anthropic
  sandbox: {enabled: true}                        # the agent's own sandbox, not a shared warm pool
  guardrails: {policyRef: default-guardrails}     # the gateway runs under a GuardrailPolicy
  model:
    backend: Vendor
    model: claude-sonnet-5                        # passed to the harness as AGENTIDP_MODEL_NAME
    vendor:
      name: anthropic
      credentialSecretRef: {name: anthropic-key, key: api-key}
```

Admission refuses a `Vendor` model in four cases:

- the harness's class does not list the vendor in `capabilities.vendorModels`;
- the agent has no sandbox of its own;
- there is no `guardrails.policyRef`;
- the harness type has no class.

The agent waits with `ModelReady` and `GuardrailReady` set to False
(`VendorCredentialMissing`) until the credential Secret exists.

**Provider policy:** the vendor counts as the model provider for the agent's provider policy and
data residency, so a ProviderPolicy or a Tenant's residency can deny it. A denial takes the vendor
out of the gateway's config, so the gateway then refuses the vendor's hosts. The agent reports
`ProviderPolicyDenied`.

## 2. What the sandbox gets

- **`HTTPS_PROXY` / `HTTP_PROXY`:** the agent's gateway, `http://<agent>-guardian.<ns>.svc.cluster.local:4001`.
- **`AGENTIDP_EGRESS_CA`:** the CA's certificate, `/etc/agentidp/egress-ca/ca.crt`. At start,
  arc-shim builds a trust bundle of the system's roots plus this CA. It then points
  `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE` and `GIT_SSL_CAINFO` at the bundle,
  and `NODE_EXTRA_CA_CERTS` at the CA alone. Every CLI the harness starts inherits these. A
  harness not built on arc-shim must do the same itself.
- **`AGENTIDP_MODEL_BASE_URL`:** the vendor's API, for a harness that calls it: its
  OpenAI-compatible API when it has one (`https://api.anthropic.com/v1` for Anthropic), else its
  own (`https://api.devin.ai` for Devin). A vendor's own CLI calls the vendor's hosts as it always
  does.
- **No sidecar and no key.** The gateway is the agent's guardian, in its own pod.

## 3. Private endpoints

To send a vendor's traffic to a private endpoint, such as a regional or VPC endpoint of the
vendor's API, set `vendors.endpoints` in the chart. The gateway still intercepts the vendor's own
host names, which the sandbox keeps calling. It sends the requests to the endpoint, and trusts
the CA you name for it in place of the system roots:

```yaml
vendors:
  endpoints:
    anthropic:
      upstream: anthropic.vpce.example.internal:443
      caPEM: |
        -----BEGIN CERTIFICATE-----
        ...
```

An agent picks up a change on its next reconcile.

## 4. Anthropic Managed Agents: the `AnthropicManaged` class

The `anthropicmanaged` class runs an [Anthropic Managed Agents](https://platform.claude.com/docs/en/managed-agents/overview)
agent. Anthropic runs the agent's loop, and its built-in tools (bash, files, code execution) run
in a container Anthropic hosts, not in the sandbox. The harness in the sandbox drives the agent
over the Managed Agents API, with Anthropic's Python SDK:

```yaml
spec:
  harness: {type: AnthropicManaged, systemMessage: "You review pull requests."}
  sandbox: {enabled: true}
  guardrails: {policyRef: default-guardrails}
  model:
    backend: Vendor
    model: claude-opus-5-5
    vendor: {name: anthropic, credentialSecretRef: {name: anthropic-key, key: api-key}}
  tools: [...]                                    # bound tools: the agent's custom tools
```

- **One agent, one environment, one session per conversation.** The harness creates a Managed
  Agents agent (the model, the system message and the bound tools) and a `cloud` environment
  with `limited` networking, in the workspace the key belongs to. Their ids, and each
  conversation's session, are kept in the agent's workspace, so a restarted sandbox reuses them.
  A change of model, system message or tools updates the agent to a new version, and the next turn
  of each conversation opens a new session on it, with the conversation so far in its first
  message.
- **The agent's bound tools run in the sandbox.** Each is a custom tool: the harness calls it
  over its ToolBinding and answers the result. The built-in tools run in Anthropic's container,
  with web search and web fetch off. Their permission policy is `auto`: a call Anthropic's
  evaluation cannot decide pauses the task as `input-required`, and the caller's answer allows or
  denies it. With no one to answer, it is denied.
- **What the gateway inspects.** The events the harness sends (messages, tool results,
  confirmations) are JSON: DLP, holds and decision logs apply. The event stream the agent answers
  on is a server-sent event stream, relayed without inspection: DLP does not see the agent's
  messages.
- **A cancel interrupts the session** (`user.interrupt`); the session stays usable.
- **Anthropic bills the agent**, its sessions and its container time to the key's account.

## 5. Devin: the `Devin` class

The `devin` class runs [Devin](https://docs.devin.ai), Cognition's software engineering agent.
Devin runs its loop on a machine of its own in Cognition's cloud; the harness in the sandbox drives
its sessions over Devin's API (v3), with a service user's key (`cog_`):

```yaml
spec:
  harness: {type: Devin, systemMessage: "You fix the bugs you are given."}
  sandbox: {enabled: true}
  guardrails: {policyRef: default-guardrails}
  model:
    backend: Vendor
    model: fast                                   # a Devin mode, or any other name for the default
    vendor: {name: devin, credentialSecretRef: {name: devin-key, key: api-key}}
```

- **One session per conversation.** The organization is the key's (`GET /v3/self`). A
  conversation's first turn opens a session with the system message, the conversation so far and
  the prompt; each later turn sends its prompt to it as a message, which also wakes a session
  Devin put to sleep. The session's id is kept in the agent's workspace, so a restarted sandbox
  reuses it.
- **A turn's answer** is Devin's messages after the prompt, read every few seconds, until the
  session waits for the user or has finished (at most two hours, `DEVIN_TURN_SECONDS`). A session
  that ends or is suspended for anything but inactivity fails the turn, with Devin's reason.
- **The model names Devin's mode** (`normal`, `fast`, `lite`, ...), passed as `devin_mode`; any
  other name leaves the organization's default.
- **No tools.** Devin's API takes no tools from its caller, so the agent's bound tools are not
  offered, and no ToolBinding is needed. Devin uses the repositories, secrets and integrations its
  organization gives it.
- **Approvals stay in Devin.** A session waiting for an action to be approved (Devin's safe mode)
  ends the turn with a note naming the session, where someone approves it.
- **A cancel terminates the session**; the conversation's next turn opens a new one.
- **What the gateway inspects.** Every call is JSON: DLP, holds and decision logs apply to the
  prompts the harness sends and the messages Devin answers with.
- **Cognition bills the sessions** (ACUs) to the key's organization.

## 6. Cursor: the `Cursor` class, after your smoke run

The `cursor` class runs Cursor's agent CLI (`agent acp`) on Cursor's own service. Its image is
built locally and never published (the CLI is proprietary), and the class is off. Cursor
documents the hosts its CLI calls (all under `cursor.sh`), how it takes a proxy and a custom CA
(`HTTPS_PROXY` with `NODE_USE_ENV_PROXY=1`, `NODE_EXTRA_CA_CERTS`), and its ACP sign-in with an
API key. It does not document how the key goes on the wire, so the gateway swaps the image's
placeholder key wherever a request carries it. Only Cursor's service can show that works:

1. Build the image and load it into your cluster: `hack/build-harness-images.sh cursor`.
2. Run the smoke run once with your own Cursor key and a model your account has (`agent models`):

   ```bash
   VENDOR_KEY_FILE=~/cursor.key MODEL=<model> hack/vendor-smoke.sh cursor
   ```

   It runs one agent through the platform's gateway, and checks that Cursor answered, that the
   sandbox holds no key, and that the gateway metered the traffic.
3. Then set `harnessClasses.cursor.enabled` and `image` in your values.

Cursor's network guide recommends against TLS inspection of its traffic. Its traffic is not
JSON, so the gateway relays it as it flows: no DLP or holds, the key, the kill switch and
metering only. Check Cursor's terms before you enable it.

Devin for Terminal and Muse Code have no class yet (`docs/guides/harness-catalog.md` says what
each is waiting on): Devin for Terminal's documentation does not name the hosts it calls, and Muse
Code will not start a turn without a model catalog it reads from an undocumented endpoint.

## 7. What it does not do

- **Content that is not JSON is not inspected.** A gRPC or Connect stream, or a server-sent event
  stream answering a GET, gets no DLP and no holds. The gateway still swaps the key, honors the
  kill switch, and meters requests and bytes.
- **A vendor's own CLI is not attributed to sessions.** It sends no session header, so its traffic
  counts per agent and per tenant, not per AgentSession.
- **Intercepting a vendor's TLS may conflict with the vendor's terms of service.** Check the
  vendor's terms before you enable a vendor-hosted model.

M51 checks all of this on the kind cluster against a mock vendor:

- the vendor gets the gateway's key;
- the sandbox holds no credential;
- the gateway redacts a secret the harness sent;
- the traffic is metered;
- a host that is not the vendor's is refused;
- every vendor-tier catalog class answers through the gateway against the mock vendor: one with
  tools (`AnthropicManaged`, the mock's Managed Agents API) from its bound tool, one without
  (`Devin`, the mock's Devin API) with its answer.

A vendor-account class (`Cursor`) has no test double: `hack/vendor-smoke.sh` is its gate.
