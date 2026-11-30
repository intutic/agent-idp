# Run Puter beside the platform

[Puter](https://github.com/HeyPuter/puter) is a web desktop: files, apps and an AI chat in the
browser. This guide runs it beside Agent-IDP so that:

- Puter's AI runs on the platform's models, on a key with a budget, metered like any agent's.
- Users sign in to Puter through the platform's Dex.
- Agents read and write a Puter user's files through an MCP tool server, `puter-mcp`, confined to
  one folder.

Puter's server is AGPL-3.0-only. This project never builds, publishes or vendors it: the example
runs upstream's image (`PUTER_IMAGE` in `hack/versions.env`, Puter 26.11 by digest), and you run
it. The two small images this project adds, `puter-model-adapter` and `puter-mcp`, are its own
(Apache-2.0).

## 1. Install

On the kind lane, bootstrap does it all:

```bash
WITH_PUTER=1 hack/kind/bootstrap.sh
```

On a cluster that already runs the platform:

```bash
hack/puter/install.sh
```

The script reads its settings from the environment (the defaults suit the kind lane):

| Variable | Default | |
|---|---|---|
| `PUTER_NAMESPACE` | `puter` | where Puter, its adapter and its agent run |
| `PUTER_DOMAIN` | `puter.localhost` | the host users reach Puter at; `api.<domain>` is its API |
| `PUTER_PROTOCOL`, `PUTER_PUBLIC_PORT` | `http`, `8080` | the scheme and port in front of Puter |
| `PUTER_MODEL_SPEC` | `{backend: ExternalAPI, provider: openai, model: mockllm}` | the model Puter offers |
| `PUTER_COST_CEILING_USD` | `5` | the budget on Puter's key |
| `PUTER_ALLOW_SIGNUP` | `0` | `1` lets Dex users create accounts (section 3) |
| `PUTER_STORAGE` | `5Gi` | Puter's volume |

It creates:

- **Puter's agent**, `ManagedAgent puter`: an External agent with no URL, a client of the
  platform's models only ([external-agents.md](external-agents.md)). The platform gives it a
  virtual key for `PUTER_MODEL_SPEC`'s model, with the budget, in `status.modelAccess`.
- **`puter-model-adapter`**, which holds that key. Puter 26.11 can send model calls to a different
  base URL only for its Ollama provider, so the adapter answers as an Ollama: it lists the one model
  and forwards Puter's chat completions, and nothing else, to the gateway's model router with the
  key. Puter sends no credential, so a NetworkPolicy lets only Puter's pods reach the adapter.
- **Puter**: one replica, its database (SQLite) and files on a volume, its config in the Secret
  `puter-config`. It offers the platform's model and no other provider; metering inside Puter is
  unlimited, because the platform's key carries the budget.
- **A Gateway of its own**, `puter-gateway`, with a route for the domain and all its subdomains.
  Puter routes on the Host header (`api.`, `site.`, `app.` and each user's subdomain). It does not
  use the platform's Gateway, which buffers every request body for the agents' guardrails.

Reach it on kind with

```bash
kubectl -n puter port-forward svc/puter-gateway 8080:80
```

and open <http://puter.localhost:8080>. Browsers resolve `*.localhost` to this machine. Sign in as
`admin` with the first password from Puter's log, and change it:

```bash
kubectl -n puter logs deploy/puter | grep 'password for admin'
```

Elsewhere, point a wildcard DNS name (`puter.example.com` and `*.puter.example.com`) at the
Gateway, attach TLS to its listener, and install with `PUTER_DOMAIN=puter.example.com
PUTER_PROTOCOL=https PUTER_PUBLIC_PORT=443`.

## 2. Puter's AI

Puter's chat (its AI app, and `puter.ai.chat` in apps) lists the model as
`<model> (Ollama)`. Every call goes:

    Puter → puter-model-adapter → gateway /llm/v1 → model router → the model

- Spend is on Puter's key. Once it reaches `PUTER_COST_CEILING_USD`, the router refuses Puter's
  calls (`budget_exceeded`). Raise it with `kubectl -n puter patch managedagent puter --type merge -p
  '{"spec":{"guardrails":{"costCeilingUSD":"20"}}}'`.
- Provider policy and residency apply to Puter's model as to any agent's.
- Guardrails (`dlp`, `promptInjection`) do not scan Puter's chats: a model client has no requests
  or replies at the gateway ([external-agents.md](external-agents.md)). Under a GuardrailPolicy
  whose provider is `intutic-proxy`, Puter's endpoint becomes its own guardian with Intutic's proxy,
  and the install points the adapter there. M65 does not exercise that path.
- To change the model, rerun the install with another `PUTER_MODEL_SPEC`. It updates the agent
  and the adapter.
- Puter shows the model's cost as zero (it treats an Ollama as local). The platform's metering
  has the real cost.

The adapter goes when Puter can call an OpenAI-compatible base URL itself. That is a trigger row in
[deferred.md](../roadmap/deferred.md); the upstream request is drafted in
[puter-base-url-issue.md](../ecosystem/puter-base-url-issue.md).

## 3. Sign-in

With a Dex client for Puter, users sign in to Puter with their platform identity. Bootstrap's
`WITH_PUTER=1` registers one. On another cluster:

1. Create the client's secret beside Dex:

   ```bash
   kubectl -n agentidp-system create secret generic puter-dex-client \
     --from-literal=client-secret="$(openssl rand -hex 24)"
   ```

2. Add the client to the chart's values and upgrade the release:

   ```yaml
   dex:
     extraClients:
     - id: puter
       name: Puter
       secretRef: {name: puter-dex-client}
       redirectURIs:
       - https://puter.example.com/auth/oidc/callback/login
       - https://puter.example.com/auth/oidc/callback/signup
       fromNamespaces: [puter]      # Puter's server calls Dex's token and userinfo endpoints
   ```

3. Rerun `hack/puter/install.sh`. It finds the Secret and configures Puter's OIDC provider:
   - users' browsers go to Dex at `apiServer.externalURL`/dex;
   - Puter's server calls Dex inside the cluster.

Puter keeps its own accounts. A Dex user signs in to the Puter account with the same verified email.
New accounts depend on `PUTER_ALLOW_SIGNUP`:

- **Off (the default):** Puter refuses a Dex user who has no account. The user sees
  "Authentication failed" on Puter's login page, and Puter's log says `User registration is
  disabled`. The admin creates the account first, with the user's email.
- **On:** Dex users get accounts on their first sign-in, with a confirmed email and a generated
  username. This also opens Puter's own signup form and
  guest accounts to anyone who can reach Puter.

## 4. Puter's files for agents

Give a namespace's agents a folder:

```bash
hack/puter/agent-files.sh my-team                 # /admin/Agents/my-team
hack/puter/agent-files.sh my-team Projects/q4     # /admin/Projects/q4
```

The script:

- runs `puter-mcp` as the Service `puter-files` in that namespace;
- gives it a Puter access token whose one permission is `fs:<folder uid>:write`, so Puter itself
  refuses it anything outside the folder (it signs in as `admin` with the first password to mint
  it; with `PUTER_TOKEN_FILE`, it uses a token the user minted instead);
- creates `puter-files-mcp`, the credential agents present to `puter-mcp`.

Then bind it to an agent:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata: {name: researcher-puter-files, namespace: my-team}
spec:
  agentRef: researcher
  toolRef: {kind: Service, name: puter-files}
  credentialSource: secret
  secretRef: puter-files-mcp
---
# in the ManagedAgent
spec:
  tools:
  - name: puter-files
    kind: Service
    url: http://puter-files:8080/mcp
    toolBindingRef: researcher-puter-files
```

The tools are `list_files`, `read_file` (at most 1 MiB), `write_file`, `make_dir`, `move` and
`delete`. Their paths are relative to the folder. `puter-mcp` refuses a path that leaves it, and
Puter refuses the token outside it. Files an agent writes show up in Puter's file manager
straight away.

Each namespace holds its own token, so one team's agents never reach another's folder. Rerun with
`PUTER_REMINT=1` to replace a token; revoke an old one in Puter's account settings, under sessions.

## 5. The console inside Puter

The platform's console signs in with a full-page redirect to Dex, which Puter's app window (a
sandboxed iframe) does not allow. Open the console in its own tab rather than as a Puter app.

## 6. Limits of the example

- **One replica.** SQLite and Puter's local object store live on one volume (`ReadWriteOnce`).
  More replicas need Puter's full stack:
  - MariaDB, or PostgreSQL;
  - Valkey in cluster mode;
  - a DynamoDB endpoint;
  - an S3 bucket.

  Puter's own self-hosting guide lists the settings. Put them in a values file and merge them into
  `hack/puter/config.py`'s output.
- **Not a chart component.** The platform's operator installs nothing upstream (decision D7). The
  example is a script you own.
- **No Puter per tenant.** The platform does not run a Puter for each tenant from a custom
  resource, and will not. Puter's server is AGPL-3.0. CNCF accepts project code under Apache-2.0
  only, and third-party components must be on its allowlist (Apache, MIT, BSD and similar); AGPL
  isn't, so shipping it would need CNCF's licensing exception process. An operator that deploys
  Puter, or a chart that defaults to Puter's image, would tie the project to AGPL in a way this
  example does not. Keep it as your own install: run one per tenant from this example if you
  need that, each in its tenant's namespace.
- **Backups:** the volume `puter-data` holds every user's files and the database.

Gate: M65 (`[nightly]`, skipped where Puter is not installed):

- a chat through Puter's API reaches the platform's model and is spend on Puter's key;
- an agent writes a file through `puter-mcp`;
- Puter serves the file back;
- a path outside the folder is refused by `puter-mcp` and by Puter.

Sign-in through Dex is checked by hand in a browser. Last checked 2026-11-29 on the GCE kind lane
(`KVM_GCE_BOOTSTRAP_ENV='WITH_PUTER=1'`), as a Dex dev user. With signup off, Puter refused the user.
With `PUTER_ALLOW_SIGNUP=1`, the same sign-in created the account and opened Puter's desktop.
