# Run a harness on a model its vendor hosts

Some agents can only use a model that their own vendor hosts, through the vendor's own protocol.
Anthropic is in the vendor table today (`pkg/modelvendor`). The platform's model router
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
  uploads and other non-JSON traffic. The gateway still swaps the key, honors the kill switch
  and meters the traffic, but it does not read the content.
- **Every request is metered** under the meters `vendor_requests` and `vendor_bytes`. The vendor
  counts and bills the tokens.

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
- **`AGENTIDP_MODEL_BASE_URL`:** the vendor's OpenAI-compatible API, when the vendor has one
  (`https://api.anthropic.com/v1` for Anthropic). This is for a harness that speaks OpenAI's
  protocol. A vendor's own CLI calls the vendor's hosts as it always does.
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

## 4. What it does not do

- **Content that is not JSON is not inspected.** A gRPC or Connect stream gets no DLP
  and no holds. The gateway still swaps the key, honors the kill switch, and meters
  requests and bytes.
- **The vendor's traffic is not attributed to sessions.** A vendor's requests carry no session
  header. The meters count per agent and per tenant, not per AgentSession.
- **Intercepting a vendor's TLS may conflict with the vendor's terms of service.** Check the
  vendor's terms before you enable a vendor-hosted model.

M51 checks all of this on the kind cluster against a mock vendor:

- the vendor gets the gateway's key;
- the sandbox holds no credential;
- the gateway redacts a secret the harness sent;
- the traffic is metered;
- a host that is not the vendor's is refused.
