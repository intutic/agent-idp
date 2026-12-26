# Contributing to Agent-IDP

Thanks for considering it. This project is early: the API is `v1beta1`, there are no releases,
and a single maintainer reviews everything ([MAINTAINERS.md](MAINTAINERS.md)). Expect review to be
slow and opinionated rather than fast.

Participation is governed by the [CNCF Code of Conduct](CODE_OF_CONDUCT.md). Security problems go
through [SECURITY.md](SECURITY.md), never a public issue.

## Before you write code

Open an issue first for anything beyond a bug fix or a doc correction. The most useful thing to
establish up front is whether the change fits the project's central constraint:

> **Every capability wraps an existing upstream; Agent-IDP does not reimplement engines.**

Sandboxing is agent-sandbox, traffic is agentgateway, identity is SPIRE, workflows are Argo,
placement is Open Cluster Management, secrets are External Secrets, model routing is LiteLLM.
A change that grows a new engine inside this repository will be asked to justify itself hard.
A change that composes another upstream honestly is the kind this project wants.

## Development setup

You need Go (see `go.mod`), Docker, `kind`, `kubectl` and `helm`. Tool binaries download into
`bin/` on demand; pinned versions live in [hack/versions.env](hack/versions.env).

```bash
hack/kind/bootstrap.sh
```

That stands up the full dev cluster — CRDs, operator, cert-manager, agentgateway, kagent,
agent-sandbox, LiteLLM, pgvector, the metering pipeline and the test doubles. It is the cluster
every end-to-end gate expects.

**Always pin your kubeconfig.** The gates run `kubectl` against whatever context is current, so
an ambient context pointing at a real cluster is a genuine hazard:

```bash
export KUBECONFIG=/tmp/kind-agentidp-kubeconfig.yaml
kubectl config current-context   # must print kind-agentidp
```

## The loop

```bash
make manifests generate helm-sync   # after any API type change
make fmt vet lint
make test                           # unit + envtest
make kind-reload                    # rebuild the operator into the dev cluster
```

Then run the end-to-end gate for whatever you touched:

```bash
E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus="M20:"
```

The whole lanes, each on a cluster `hack/kind/bootstrap.sh` built:

| Target | What it runs | Time |
|---|---|---|
| `make e2e-fast` | every gate but the nightly and fleet ones | about 2 h 45 min |
| `make e2e-nightly` | real vLLM on CPU, every harness in the catalog, a twenty-minute turn | about 3 h 45 min, and 25 min of image builds the first time |
| `make e2e-fleet` | the fleet gates, against a fleet lane you bring up first ([docs/guides/fleet.md](docs/guides/fleet.md)) | about 25 min |

`make help` lists the options some gates need. When you are done, `make kind-clean` removes the cluster and our
images. It also empties Docker's unused build cache, other projects' included.

The harness matrices (M25, M25b, M30, M31b, M45b, M47–M50) run every catalog class whose image the
cluster has. `E2E_SKIP_HARNESS_CLASSES=openwebui` leaves out a class you have not built: Open
WebUI's image is several GB, so CI's conformance job builds and checks it, and a laptop cluster
loads it only when you build it on purpose.

**The milestone gates do not run in CI.** GitHub Actions runs build, tests, lint and harness conformance; the
E2E workflow is manual (`workflow_dispatch`) because the dev cluster did not fit on a hosted runner.
Measured across three dispatches in September 2026, when the repository was private and a runner had
2 cores: the bootstrap reached step 11 or 12 of 15 with the node at 95% of its CPU requests, and
Kueue's or Kyverno's controllers could not be scheduled, before our own chart installed and before any
test pod ran. The repository is public now, so a hosted runner has 4 cores; nobody has tried the
bootstrap on one. Roughly 8 vCPU is the first size worth trying, via the workflow's `runner` input and a
self-hosted label.

So the live verification for a change is the one you run locally, and a PR should say which
gates were run and what they reported.

Before opening a PR, `make lint`, `make test` and `make verify-generate` must pass. The last one
runs the drift checks too (`check-rbac-sync`, `check-chart-gates` and others), which exist because each
one caught a real, silent drift — generated manifests out of date, chart RBAC diverging from `config/rbac/role.yaml`, and a values gate that
stopped rendering what it claimed to.

## What a change is expected to carry

- **A live gate, not only unit tests.** Anything that reconciles, admits, routes or meters needs
  an end-to-end test that exercises it on the kind cluster. Envtest proves the controller agrees
  with itself; the kind lane proves it works.
- **Honest failure.** A path that cannot be implemented returns a real error and shows in a
  condition — never a silent no-op, never a fabricated success. For example, an agent whose
  `GuardrailPolicy` asks for what this install cannot enforce gets the reason `UnsupportedField`
  (`unenforceableFields` in `internal/controller/guardrail.go`).
- **Comments that explain why.** The surrounding code documents the non-obvious decision, the
  upstream quirk, or the bug that motivated a line. Match that density; skip the narration of
  what the code plainly does.
- **The Apache-2.0 header** on every new Go file, matching the existing ones.
- **No code from projects whose licenses forbid it.** Integrations with such projects follow a
  clean-room process. Multica is the current case: read [docs/ecosystem/multica.md](docs/ecosystem/multica.md)
  before touching `pkg/connector/multica` or `images/mock-multica`.

## Commits and pull requests

**Sign off every commit** (`git commit -s`). The `Signed-off-by` line it adds says you agree to the
[Developer Certificate of Origin](https://developercertificate.org/): you wrote the change, or have
the right to submit it, under this project's license (Apache-2.0). A pull request with an unsigned
commit is not merged; `git rebase --signoff main` signs a branch you already have.

Commit subjects name the milestone or surface they belong to, e.g.
`M23: fleet placement — withdraw on residency change`. Explain in the body what the change does
and what you verified, including which gates you ran and their results. If you found something
that contradicts the project's documentation, say so in the PR rather than quietly working around
it — that write-up is more valuable than the fix.
