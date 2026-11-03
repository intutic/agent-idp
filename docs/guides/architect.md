# Architect: running a locked plan on the platform

[Architect](https://github.com/intutic/architect) reviews, checks and locks plans for code changes. With
`PLAN_EXECUTION=on` it can hand a **locked** plan to an agent here, follow it, relay the agent's approval requests to
people, and stop the run if the plan changes. This is the platform side of that: what an operator sets up so Architect
can call it. It uses only what [products-on-the-platform.md](products-on-the-platform.md) and
[async-tasks-and-approvals.md](async-tasks-and-approvals.md) already describe; nothing here is a new API.

Architect never creates agents. An operator applies a few **profiles** (a `ManagedAgent` and the policies around it) and
lists, in Architect's `PLAN_RUN_PROFILES`, the `(namespace, agent)` pairs it may call. Which harness runs (Claude Code,
Codex, TrueForge, ...) is the profile's choice, not Architect's.

## What Architect does with the gateway

Per run, with its own ServiceAccount token (audience `agentidp-gateway`, re-read from a projected file on every call):

1. `message/send` with `configuration.blocking: false`, `contextId: architect-run-<id>` (so a restarted start cannot open
   a second conversation) and the plan as a text part.
2. `tasks/get` about every 30 seconds. `completed` ends the run; the answer is the `reply` artifact, or the final status
   text when a harness sets no artifact.
3. When the task needs a person: it shows the pending approval's `rule` and `reason`, and sends the person's verdict as
   the `agentidp.approval` data part on the task. The verdict is recorded by the gateway **as Architect's
   ServiceAccount**; Architect keeps the human's login in its own trail.
4. `tasks/cancel` when a person cancels, when the plan is edited or unlocked mid-run, or when the run passes its maximum
   time.

Two ways a hold shows up, and Architect reads both. A harness on the Python shim reports `input-required` with a
top-level `agentidp.approval` part. A harness on the Go SDK keeps the task `working` and reports the hold as a step:
`agentidp.event` -> `data` -> `agentidp.approval` with `phase: Pending`.

## Set it up

```yaml
# 1. The profile. session-scoped sandbox: one conversation per run.
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: coder, namespace: team-a}
spec:
  harness: {type: ClaudeCode}           # or Codex, TrueForge, ... (ClaudeCode: build the image yourself, see byo-harness.md)
  sandbox: {enabled: true, scope: session, ttlSeconds: 1800}
  guardrails: {policyRef: coder-guardrails}
  model: {backend: ExternalAPI, provider: anthropic, model: <model>, apiKeySecret: coder-key}
---
# 2. Spend: cap one run, and hold what you want a person to see. loopBurn.maxUSDPerRun is the hard cap that matters;
# Architect's own PLAN_RUN_DAILY_USD_CAP is only a backstop.
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: coder-guardrails, namespace: team-a}
spec:
  dlp: {secrets: true, action: approve}
  loopBurn: {maxUSDPerRun: 5}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: coder-secrets, namespace: team-a}
spec:
  match: {riskClasses: ["dlp.gitlab-token"]}
  minApprovals: 1
  ttlSeconds: 1800
---
# 3. Let Architect's ServiceAccount decide those approvals in THIS namespace only. agentidp-approver is a namespaced Role
# (update on approvalrequests/status): the chart creates it in its release namespace and in approvals.additionalNamespaces.
# Without it the gateway answers "may not decide approvals" and Architect shows the person that their verdict was NOT delivered.
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: architect-approver, namespace: team-a}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: agentidp-approver}
subjects: [{kind: ServiceAccount, name: architect-app, namespace: architect}]
```

Ready-to-apply copies of these manifests are in [docs/examples/architect/](../examples/architect/): `profile.yaml` and
`caller-rbac.yaml`. The second also grants `get` on `agentsessions`, which the platform API's usage endpoint needs (it
impersonates the caller; without it usage answers 403 and Architect notes once in the run's trail that spend is not being
counted).

An agent that has to push a branch to a **private** repository (the `repos` clone is unauthenticated https only) is built in
[docs/examples/architect/harness-coder/](../examples/architect/harness-coder/): Claude Code plus ssh through the guardian's proxy and a
one-repo deploy key, with `Signed-off-by` on its commits. Verified live; the README has the build, the key and the caveats.

Also: let the `architect` namespace reach the gateway through your NetworkPolicies, and make sure the gateway accepts
Kubernetes ServiceAccount tokens for the audience `agentidp-gateway` (the default `inboundAuth` does). Private
repositories: the platform clones unauthenticated https only, so a profile working on a private repo carries its own git
credential (a `ToolBinding` / secret on this side); Architect never holds or forwards one.

## Checking it by hand

```sh
TOKEN=$(kubectl -n architect create token architect-app --audience agentidp-gateway --duration 1h)
curl -s -H "Authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/team-a/coder/ \
  -d '{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"configuration":{"blocking":false},
       "message":{"kind":"message","role":"user","messageId":"m1","contextId":"architect-check-1",
                  "parts":[{"kind":"text","text":"hello"}]}}}'
```

A `task` with state `working` or `submitted` and an id starting `agentidp:` means the caller, the route and the agent
are right. With the mock LLM, a plan node containing `mockllm-slow-<seconds>` holds the turn (to try cancel and
"plan edited mid-run"), and one containing a `glpat-` token trips the hold-for-approval path above.

## What it does not do yet

No workspace or file retrieval (the agent should open a pull request; Architect's PR check verifies it). Usage
(`GET /api/v1/sessions/<ns>/<session>/usage`) needs Architect's `IDP_API_URL`, the API's CA in the Architect pod
(`NODE_EXTRA_CA_CERTS`; the API is HTTPS with a cert-manager certificate) and the `get` right above. It was verified live
with the right CA and RBAC; the mock LLM reports no tokens, so the numbers were zero. Approvals are attributed to the ServiceAccount, not to
the person. Streaming steps (`tasks/resubscribe`) instead of polling is a possible follow-up.

## Architect in another cluster

Verified 2026-11-02 with Architect on one GKE cluster and the platform on a dedicated one. The gateway is an internal load
balancer (give the Gateway `spec.infrastructure.annotations` `networking.gke.io/load-balancer-type: Internal`; GKE does not
convert a Service already created as external, so delete it once and the controller recreates it). It accepts the other
cluster's projected token once its issuer is in `agentgateway.inboundAuth.providers`
(`{issuer, audiences: [agentidp-gateway], jwksURL: <issuer>/jwks}`). Three things differ from the same-cluster setup:

- **Approvals relayed through the gateway** need the caller's issuer in `agentgateway.extProc.approvalTrustedIssuers`
  (default empty: only this cluster's service accounts may decide). Such a caller is not a service account of this cluster,
  so it never takes that identity: it is recorded as `oidc:<subject>` (for Architect,
  `oidc:system:serviceaccount:architect:architect-app`) with no service-account groups, and a RoleBinding has to name that
  user. A local service account of the same name, or a group grant to local service accounts, does not reach it. The
  admission webhook accepts the same form and nothing else with an `oidc:` prefix.
- **Usage** needs the platform API to accept the other cluster's token. The API takes one OIDC issuer: set
  `apiServer.oidc` to the other cluster's issuer (`jwksURL: <issuer>/jwks`, `clientID: agentidp-gateway`,
  `usernameClaim: sub`), which replaces Dex sign-in (turn Dex off; its client uses the same id). Bind
  `get agentsessions` to `oidc:system:serviceaccount:<ns>:<name>`. The API is HTTPS with a cert-manager certificate for its
  in-cluster name, so expose it on an internal load balancer of its own and have the caller map that name to the address
  (`hostAliases`) and trust the certificate's CA (`NODE_EXTRA_CA_CERTS`). A session's cost is a Kubernetes quantity
  (`"usdCost": "1m"` is $0.001).
- **A provider model for an ExternalAPI agent** must exist in LiteLLM (`POST /model/new` with the provider key and per-token
  prices; the chart's `litellm.config.modelList` has no way to pass a key). Without a price the agent's
  `loopBurn.maxUSDPerRun` computes $0 and never trips.
