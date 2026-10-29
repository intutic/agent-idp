# agent-idp

A Kubernetes-native control plane for deploying, sandboxing, and governing AI agents.

## Description

Agent-IDP composes [kagent](https://kagent.dev) (agent CRDs), [KubeRay](https://ray-project.github.io/kuberay/)/vLLM
(model serving), [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) (isolated
execution), [Argo Workflows](https://argo-workflows.readthedocs.io) (model/pipeline automation), and a guardrail
sidecar behind a single `ManagedAgent` custom resource. It enforces fail-closed provider/jurisdiction policy via
admission webhooks, meters token/GPU/sandbox usage through OpenTelemetry, and ships as one Helm chart across
BYOC, SaaS, and air-gapped appliance deployment modes.

Development status: implementing the BYOC MVP (P1) milestones. The design lives under `docs/`: the Agent
Runtime Contract in `docs/spec/`, the build order and deferrals in `docs/roadmap/`, live-lane records in
`docs/lanes/`, and upstream proposals in `docs/rfcs/`.

## Getting Started

### Prerequisites
- go version v1.24.6+
- docker version 17.03+.
- kubectl version v1.11.3+.
- Access to a Kubernetes v1.11.3+ cluster.

### To Deploy on the cluster
**Build and push your image to the location specified by `IMG`:**

```sh
make docker-build docker-push IMG=<some-registry>/agent-idp:tag
```

**NOTE:** This image ought to be published in the personal registry you specified.
And it is required to have access to pull the image from the working environment.
Make sure you have the proper permission to the registry if the above commands don’t work.

**Install the CRDs into the cluster:**

```sh
make install
```

**Deploy the Manager to the cluster with the image specified by `IMG`:**

```sh
make deploy IMG=<some-registry>/agent-idp:tag
```

> **NOTE**: If you encounter RBAC errors, you may need to grant yourself cluster-admin
privileges or be logged in as admin.

**Create instances of your solution**
You can apply the samples (examples) from the config/sample:

```sh
kubectl apply -k config/samples/
```

>**NOTE**: Ensure that the samples has default values to test it out.

### To Uninstall
**Delete the instances (CRs) from the cluster:**

```sh
kubectl delete -k config/samples/
```

**Delete the APIs(CRDs) from the cluster:**

```sh
make uninstall
```

**UnDeploy the controller from the cluster:**

```sh
make undeploy
```

## Operations

**Admission webhooks fail closed.** The ManagedAgent/ModelRoute/ModelPool webhooks are
registered with `failurePolicy: fail`, scoped narrowly to this project's own CRDs (create/
update on managedagents, modelroutes, modelpools only — never core Kubernetes resources or
other CRDs), so a dead webhook can only block writes to *this project's* objects, never the
rest of the cluster. If the operator is down hard and you need emergency write access to
Agent-IDP CRs before it can come back up, the escape hatch is:

```sh
kubectl delete validatingwebhookconfiguration agentidp-validating-webhook-configuration
kubectl delete mutatingwebhookconfiguration agentidp-mutating-webhook-configuration
```

The `ProviderPolicy` PRC-jurisdiction rule still holds even with both webhooks deleted — it
is enforced as a CEL rule directly on the CRD schema, not only in webhook code, so removing
the webhooks does not open that specific compliance gap. Re-apply
`config/webhook`/`config/certmanager` (or redeploy via Helm) once the operator is healthy
again.

## Platform API and console

The Kubernetes API is the platform's write API and its authority; the operator also serves a
read/aggregation API and a console for people who are not living in `kubectl`. Both come from the
operator binary (`internal/apiserver`, the console under `console/` embedded at build time) on
port 8091 with TLS (the chart's cert-manager `Certificate`; a self-signed certificate without it).

Every request carries a Kubernetes bearer token. The API authenticates it with a `TokenReview`
and then **impersonates the caller** for every read and for the one write it offers, so what a
token sees is exactly what its RBAC allows and nothing the API grants: a ServiceAccount bound to
`agentidp-viewer` in one namespace lists that namespace's agents, a token with no roles lists
nothing, a decision on an ApprovalRequest needs M18's approver Role and is recorded under the
caller's own name. Usage and anomalies from the metering store are attached to an agent only
after the impersonated read of that agent succeeded.

```bash
TOKEN=$(kubectl create token my-viewer -n my-team --duration=1h)
curl -sk -H "Authorization: Bearer $TOKEN" https://agentidp-api.agentidp-system.svc:8091/api/v1/agents
```

| Endpoint | What it returns |
| --- | --- |
| `GET /api/v1/me` | the authenticated identity |
| `GET /api/v1/namespaces` | namespaces the caller may list agents in |
| `GET /api/v1/agents[?namespace=]` | agents with card risk, endpoint, 24 h / 30 d usage, anomaly count |
| `GET /api/v1/agents/{ns}/{name}` | the agent with conditions, card, sessions and anomalies |
| `GET /api/v1/sessions?namespace=[&agent=]` | sessions |
| `GET /api/v1/tenants` | tenants with agent counts and usage |
| `GET /api/v1/approvals[?namespace=][&phase=]` | the approvals inbox (Pending by default) |
| `POST /api/v1/approvals/{ns}/{name}/decision` | `{"verdict":"Approve"\|"Deny","comment":""}`, attributed to the caller |

The same API is a gRPC service on the same port —
[`agentidp.platform.v1.PlatformService`](proto/agentidp/platform/v1/platform.proto), served by
connect-go as gRPC, gRPC-Web and Connect, with server reflection — behind the same
authentication (send the token as `authorization` metadata). It adds one call JSON cannot do
well: `WatchApprovals` streams a namespace's inbox and every change to it, under the caller's
own `watch` permission. Generated Go client and server: `pkg/platformpb` (`make proto`).

```bash
grpcurl -insecure -H "authorization: Bearer $TOKEN" agentidp-api.agentidp-system.svc:8091 \
  agentidp.platform.v1.PlatformService/ListAgents
grpcurl -insecure -H "authorization: Bearer $TOKEN" -d '{"namespace":"my-team"}' \
  agentidp-api.agentidp-system.svc:8091 agentidp.platform.v1.PlatformService/WatchApprovals
```

The console at `/console/` (Agents, agent detail, Approvals inbox, Tenants) keeps its token in
the browser session only. Build it locally with `make console` (Node); the container build does it
itself.

### Signing in with OIDC

The console can sign people in with an OpenID Connect provider instead of a pasted token
(Authorization Code + PKCE; the console is a public client). The API verifies the provider's ID
tokens itself (signature, issuer, audience, expiry) and impersonates `oidc:<email>` in
`oidc:<group>`, so RBAC bound to those names decides what each person sees. It works on any
cluster, including managed control planes that take no custom OIDC issuer. Kubernetes tokens keep
working alongside.

- **Bundled Dex** (`dex.enabled`): served under `/dex` on the API's own origin, so one
  port-forward or ingress carries the console, the API and the sign-in pages. Set
  `apiServer.externalURL` to where browsers reach the API, and `dex.connectors` to your upstream
  identity (GitHub, Google, LDAP, SAML, OIDC — Dex's own connector config). `dev-values.yaml`
  adds local accounts: `alice` and `bob` (agentidp-viewer), `carol` (no roles); each password is
  the user name.
- **Your own provider** (Keycloak, Okta, Google...): set `apiServer.oidc.issuerURL` and
  `apiServer.oidc.clientID`, and register `<externalURL>/console/callback` as a redirect URI.

```bash
kubectl -n agentidp-system port-forward svc/agentidp-api 8091   # then open https://localhost:8091/console/
kubectl create clusterrolebinding alice-viewer --clusterrole=agentidp-viewer --user=oidc:alice@example.com
```

## Agents, harnesses and the Agent Runtime Contract

A `ManagedAgent` names its harness with `spec.harness.type`:

- **`Declarative`**: kagent runs the agent from `systemMessage`, `model` and `tools`; there is no image to build.
- **A harness class** (`LangGraph`, `ClaudeCode`, `Codex`, `QwenCode`, ... — every built-in one is in
  [docs/guides/harness-catalog.md](docs/guides/harness-catalog.md) — or one you add): a cluster-scoped `HarnessClass`
  supplies the image and defaults. The chart installs the built-in ones (`harnessClasses` values, generated from
  `hack/harness-catalog.yaml`); `kubectl get harnessclasses` lists what a cluster offers. The coding-agent CLIs run on four protocol-family adapters in
  `images/arc-shim` (Claude Code's stream-json, Codex's app-server, Pi's RPC, and the Agent Client Protocol, which
  carries Qwen Code and other ACP agents), so another CLI of a family needs an image, not an adapter.
- **`Custom`** with `spec.harness.image`: your own harness, for one agent.
- **`External`** with `spec.harness.external.url`: an A2A agent that runs off the platform. Nothing runs for it;
  the gateway fronts its URL with its own TLS and credential, and it gets caller authentication, guardrails at the
  gateway, metering and a card like any agent. See [docs/guides/external-agents.md](docs/guides/external-agents.md).

A class or Custom harness runs in agent-sandbox. On kagent 1.0 it can run in kagent itself instead
(`sandbox.enabled: false`), as a kagent byo Harness through `arc-kagent-bridge`, which every built-in image carries.

[docs/guides/byo-harness.md](docs/guides/byo-harness.md) walks through bringing your own harness either way.

A turn is an A2A task (contract 0.3 and later; the contract is at 0.6.0): a client can send without waiting, follow the task's steps by stream or poll,
cancel it, have its updates pushed to a webhook, approve what it waits on from the task itself, and come back to it
after a restart ([docs/guides/async-tasks-and-approvals.md](docs/guides/async-tasks-and-approvals.md)). A product that
runs agents for its users uses the platform through that, the platform API's conversations and the Kubernetes API
([docs/guides/products-on-the-platform.md](docs/guides/products-on-the-platform.md)). Two are built in:

- **Multica**: a `RuntimeConnector` serves Multica's runtime protocol from a platform agent, so a Multica board's
  tasks run on the platform ([docs/guides/multica-runtime.md](docs/guides/multica-runtime.md); internal use until
  the licence review in [docs/ecosystem/multica.md](docs/ecosystem/multica.md)).
- **TrueForge**: besides running as a harness, it can use the platform's gVisor sandboxes for its agents' code, served
  by a `SandboxService` ([docs/guides/trueforge.md](docs/guides/trueforge.md)).

A self-hosted model (`ModelPool`) can be routed through the shared Gateway instead of its own Service
(`routing.mode: InferencePool`): llm-d's endpoint picker then chooses the replica per request by load
and prefix-cache hits, and a second pool can take a weighted share as a canary. See
[docs/guides/inference-pool-routing.md](docs/guides/inference-pool-routing.md). A Standalone pool whose
`autoscaling.maxReplicas` lies above its floor scales on CPU with a HorizontalPodAutoscaler
([docs/guides/modelpool-autoscaling.md](docs/guides/modelpool-autoscaling.md)).

A harness whose model only its vendor hosts (`model.backend: Vendor`) reaches the vendor through
its egress gateway. The gateway terminates the vendor's TLS with a CA of the agent's own, holds the
vendor's key in place of the sandbox, inspects JSON calls the way the model proxy does, and meters
the traffic ([docs/guides/vendor-models.md](docs/guides/vendor-models.md)).

A GuardrailPolicy with `provider: intutic-proxy` runs [Intutic](https://github.com/intutic/intutic)'s own
governance proxy beside the agent's guardian. Each model call then passes through both, the guardian holding the
key, and Intutic enforcing the SOPs from the policy's ConfigMap. A tool call an SOP refuses never reaches the
harness, and it is recorded in the agent's decision log. With `intutic.toolGates`, Intutic's own tool-call gates run
in the agent's sandbox too: the harness asks them before each bound tool call, and a call an SOP holds for review
waits for a person's approval as an ApprovalRequest ([docs/guides/intutic.md](docs/guides/intutic.md)).

A `ManagedAgent` with `spec.placement` runs on member clusters instead of the hub. The hub chooses them from its own
`FleetCluster` records (jurisdiction, region, tenant reservation, who runs the cluster), and Open Cluster Management or
Karmada delivers it; one agent may span both. See [docs/guides/fleet.md](docs/guides/fleet.md).

Any harness other than `Declarative` is a container that speaks the
[Agent Runtime Contract](docs/spec/agent-runtime-contract.md): A2A JSON-RPC (v1.0 and v0.3) on port 8080 with an agent
card, and its model, tools and public address handed to it as `AGENTIDP_*` and `TOOL_<NAME>_*` environment variables,
never a model credential. To wrap an existing Python framework, subclass the adapter in `images/arc-shim/arc_shim.py` and
implement `reply()`; `images/harness-langgraph` is a worked example. For Go, the SDK in `sdk/go/arc` does the same, plus
the A2A gRPC binding; `images/harness-echo` is built on it. Bound MCP tools are reached over the stateless MCP
2026-07-28 revision, the only one the SDK, the shim and `memory-mcp` speak (a bound tool server must speak it too).

The platform then gives the harness a sandbox (gVisor by default, real `runsc` on the kind lane too, optionally one per session, with idle suspend or, on GKE, a
memory snapshot), model access through the guardian sidecar and the agent's LiteLLM key, guardrails, bound tools and
memory, metering, a default-deny network policy, and a gateway A2A address with an AgentCard.

Check an image against the contract before deploying it; this runs it next to a mock model and prints one line per
requirement:

```sh
make harness-conformance IMAGE=<your-image>
```

### Calling an agent

Every agent answers at `http://agentidp-gateway.<release-namespace>.svc.cluster.local/a2a/<namespace>/<agent>/`,
and the gateway requires a JWT from the caller (`agentgateway.inboundAuth`). A workload presents a projected
service-account token for the gateway's audience; a person, an ID token from the chart's Dex for its `agentidp-gateway`
client, or from any issuer listed in `agentgateway.inboundAuth.providers`:

```sh
TOKEN=$(kubectl -n my-team create token my-caller --audience agentidp-gateway)
curl -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/my-team/my-agent/ \
  -d '{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"role":"ROLE_USER","messageId":"m1","parts":[{"text":"hello"}]}}}'
```

The gateway answers 401 without a valid token, removes the token before the agent sees the request, and records the
caller on the conversation: a `contextId` continues only the caller's own conversations. An agent's card
(`.well-known/agent-card.json`) needs no token. `mode: none` turns this off, in `devMode` only.

## Project Distribution

Following the options to release and provide this solution to the users.

### By providing a bundle with all YAML files

1. Build the installer for the image built and published in the registry:

```sh
make build-installer IMG=<some-registry>/agent-idp:tag
```

**NOTE:** The makefile target mentioned above generates an 'install.yaml'
file in the dist directory. This file contains all the resources built
with Kustomize, which are necessary to install this project without its
dependencies.

2. Using the installer

Users can just run 'kubectl apply -f <URL for YAML BUNDLE>' to install
the project, i.e.:

```sh
kubectl apply -f https://raw.githubusercontent.com/<org>/agent-idp/<tag or branch>/dist/install.yaml
```

### By providing a Helm Chart

Agent-IDP ships a hand-maintained chart at `charts/agent-idp/` (operator, webhooks, guardian, LiteLLM, metering,
Postgres, network policy, and Kyverno baseline templates — see the implementation plan for the full structure).
Run `make helm-sync` to refresh the chart's `crds/` directory from `config/crd/bases` after changing any API type.
This chart is not generated by the kubebuilder `helm/v2-alpha` plugin — that plugin's `dist/chart` output is not
used by this project.

## Contributing

This is currently a solo-maintained implementation of the Agent-IDP design. Issues and PRs welcome once the
project is public; see `AGENTS.md` for the codebase layout and conventions.

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

