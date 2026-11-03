# harness-coder: a Claude Code agent that pushes a branch to a private repo

What a plan run needs to end in a branch on a **private** repository, which idp's `repos` clone cannot do (it is
unauthenticated https only). Verified 2026-11-03 on a dedicated GKE cluster with Architect as the caller: the agent cloned a
private repo over ssh, committed one file and pushed a branch; a person opened the pull request; Architect's PR verifier passed.

It is `images/harness-claudecode` plus four things:

| Piece | Why |
| --- | --- |
| `openssh-client` and `git` | the agent pushes with plain `git` |
| `ssh-proxy.py` | the sandbox reaches the network only through the guardian's HTTP CONNECT proxy (`HTTPS_PROXY`), which allowlists by host name and not by port. This is an ssh `ProxyCommand` that tunnels through it, so git uses `ssh://git@ssh.github.com:443/OWNER/REPO.git` (GitHub serves ssh on 443) |
| `entrypoint.sh` | writes the key from the `DEPLOY_KEY` env value to `/tmp/ssh`, sets `GIT_SSH_COMMAND`, the agent's git identity, and a global `prepare-commit-msg` hook that adds `Signed-off-by:` as that identity so a repo's DCO check accepts the commit. It sets the hooks path through `GIT_CONFIG_*`, which outranks a repo's own `core.hooksPath` |
| `agent.yaml` | the `ManagedAgent` and its `GuardrailPolicy` (egress allowlist, spend cap) |

## Build

The Claude Code CLI is proprietary: build into your own private registry and never publish the image.

```bash
docker buildx build --platform linux/amd64 -f docs/examples/architect/harness-coder/Dockerfile \
  --build-context coder=docs/examples/architect/harness-coder \
  --build-arg BRIDGE_IMAGE=REGISTRY/arc-kagent-bridge:TAG --build-arg CLAUDE_CODE_VERSION=VERSION \
  -t REGISTRY/harness-coder:TAG --push images
```

## The deploy key

A deploy key is the narrowest credential that can push: one repository, no account access. It cannot open a pull request, so a
person (or a fine-grained token, which only a browser can create) opens it from the pushed branch.

```bash
ssh-keygen -t ed25519 -N "" -C "plan-run-agent" -f deploykey
gh api -X POST repos/OWNER/REPO/keys -f title="plan-run-agent" -f key="$(cat deploykey.pub)" -F read_only=false
kubectl -n team-a create secret generic coder-deploykey --from-file=id_ed25519=deploykey
shred -u deploykey deploykey.pub 2>/dev/null || rm -f deploykey deploykey.pub
```

Delete the key from the repo (`gh api -X DELETE repos/OWNER/REPO/keys/ID`) when the check is over. The Secret is passed as an environment value; the
entrypoint writes it to a `0600` file and removes it from the environment before the harness starts, but the agent can run commands in
its sandbox and so can read that file: keep the key to one throwaway or low-risk repo.

## Writing the plan

Architect cuts each plan node's description at **300 characters** in the run prompt, so write steps as several short nodes (the
repo URL and branch name in the first, "commit and push, do not open a PR" in the second, what must not change in a constraint).
The agent stops and says so when a step is cut off; it does not guess.

## What to expect

- The first message of a run waits for the sandbox to pull the image and boot (20 to 30 s); Architect gives it 90 s.
- Spend is visible: a session shows its tokens and cost, and a streamed call over `loopBurn.maxUSDPerRun` or the agent's `costCeilingUSD`
  latches the breaker, after which every call is refused with 403 and the turn fails at once.
- This image is not part of the harness catalog or CI matrix (the CLI cannot be published), so nothing builds it for you.
