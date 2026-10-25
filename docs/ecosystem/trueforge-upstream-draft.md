# TrueForge upstream: the bearer-token issue and patch

> **Status (2026-10-25):** the issue is open, narrowed to authentication:
> [truefoundry/trueforge#1160](https://github.com/truefoundry/trueforge/issues/1160). Standalone
> configuration of the `truefoundry` provider was already asked for in
> [#466](https://github.com/truefoundry/trueforge/issues/466), so #1160 points there instead of
> repeating it. TrueForge's CONTRIBUTING.md asks for a maintainer's approval on the issue before a
> pull request; the PR below waits for it. Patch file:
> [trueforge-tfy-auth-token.patch](trueforge-tfy-auth-token.patch), against `truefoundry/trueforge`
> main at `10908803`, identical to v0.180.0 for these files. The text below is the original draft,
> kept for the record; #1160 is what was sent.

---

## Issue

**Title:** Let standalone deployments use the `truefoundry` sandbox provider (server URL + optional bearer token)

**Body:**

### Problem

`TFYSandboxProvider` speaks a small, provider-neutral HTTP contract:

- `POST {server}/exec` with `{sandbox_id, command, cwd, env, timeout}` answers an `ExecResult`;
- `POST {server}/files/upload?sandbox_id=&path=` takes the file as the body;
- downloads and stat go through `exec`.

Any platform can serve that contract from its own sandboxes. Two things keep a standalone
(OSS) TrueForge from using such a server today:

1. **Configuration.** The `truefoundry` provider can only be configured in TrueFoundry mode:
   `resolveTrueFoundrySandboxProviderConfig` throws in standalone, and the settings API
   (`PUT /api/v1/settings/sandbox-providers`) accepts only `type: daytona`. A standalone
   deployment has no way to point TrueForge at a self-hosted sandbox server.
2. **Authentication.** The provider sends no credential, so a server can only rely on network
   isolation to know who is calling. That works inside one cluster, but not for a server run by
   another team or another platform.

### Proposal

1. **Bearer token.** An optional `authToken` on `TFYSandboxProvider`, sent as
   `Authorization: Bearer <token>` on `/exec` and `/files/upload`. No token, no header, so
   existing deployments are unchanged. (Patch below.)
2. **Standalone configuration.** A way to configure the `truefoundry` provider in standalone
   mode with `server_url`, an optional token, and `exec_timeout_ms`. Two options:
   - env vars like TrueFoundry mode's, for example `SANDBOX_PROVIDER=truefoundry`,
     `SANDBOX_SERVER_URL`, `SANDBOX_SERVER_TOKEN`; or
   - a `type: truefoundry` manifest on the settings API, with the token redacted like Daytona's
     `api_key`.

   The settings API is public OpenAPI that generates your SDKs, so we'd rather follow your lead
   on which you prefer.

Code Mode's NATS bridge (`nats_bridge_url`) would stay optional: a server that doesn't offer
Code Mode would answer the transport's calls with a clear error.

### Context

We run TrueForge as an agent runtime on Agent-IDP, a Kubernetes platform for agents, and serve
this sandbox contract from gVisor sandboxes. We checked TrueForge 0.180.0's own
`TFYSandboxProvider` class against our server: create, layout discovery, exec with env, upload,
download, and the tenant check. Happy to contribute item 1 (below) and item 2 in whichever shape
you choose.

---

## Pull request (after approval)

**Title:** feat(core): optional bearer token for the truefoundry sandbox provider

**Body:**

Adds an optional `authToken` to `TFYSandboxProviderOptions`. When set, every request to
`serverUrl` (`/exec`, including the layout probe, and `/files/upload`) carries
`Authorization: Bearer <token>`. Unset or empty sends no Authorization header, exactly as
before.

- `packages/trueforge-core/src/core/sandbox/provider/TFYSandboxProvider.ts`: the option and
  one `headers()` helper used by both requests.
- `packages/trueforge-core/tests/core/sandbox/provider/tfyUpload.test.ts`: the token reaches
  the upload, the layout probe and the exec; no token sends no header.

Closes #<issue>.

🤖 Generated with [Claude Code](https://claude.com/claude-code)
