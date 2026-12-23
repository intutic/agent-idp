# Module and organization migration runbook

**Status:** done. The module is `github.com/intutic/agent-idp` and the image prefix is `ghcr.io/intutic`, applied with the script below on 2026-09-20 after the repository moved to the `intutic` organization.

This runbook stays, because one move may not be the last: a donation to a vendor-neutral organization (see [docs/ecosystem/cncf-sandbox-application.md](../ecosystem/cncf-sandbox-application.md)) would mean renaming again. Go import paths are never redirected, so each move breaks every downstream importer — cheap now, while there are none, and progressively expensive later.

## Prerequisites (owner decisions, in order)

1. **Pick the module path.**
   - `github.com/<org>/agent-idp` needs only a GitHub organization.
   - A vanity path like `agentidp.io/agent-idp` also needs the domain, plus a web page serving `go-import` meta tags that point at the repository. More work, but the path survives a future move of the repository.
2. **Create the destination.** Create the organization (and domain, if vanity), and transfer or push the repository there. GitHub redirects the old repository URL after a transfer, but Go import paths are not redirected, so the rename below is still required.
3. **Pick the image registry prefix**, e.g. `ghcr.io/<org>`, and make sure CI can push to it.
4. **Settle licensing and governance files** first if the move coincides with a public or CNCF launch (see [docs/ecosystem/cncf-sandbox-application.md](../ecosystem/cncf-sandbox-application.md)).

## Steps

1. **Dry run.** Rewrites a throwaway copy of the repository and verifies it; the working tree is not touched:

   ```sh
   hack/migrate-module.sh --module github.com/<org>/agent-idp --image-prefix ghcr.io/<org>
   ```

   It rewrites the module path everywhere — every Go import, the root and `images/*` `go.mod` files, `PROJECT`, chart metadata and docs — and the `agentidp/<image>` references in charts, bootstrap scripts, tests and fixtures. It then checks:
   - `go build` and `go vet` pass across all four modules;
   - `make manifests generate` output is byte-identical;
   - the unit and envtest suites pass;
   - the chart renders;
   - no occurrence of the old path remains.

   Pass `--keep` to inspect the rewritten copy.

2. **Apply** on a branch: `hack/migrate-module.sh --module … --image-prefix … --apply`, then review `git diff`.
3. **Rebuild from a clean checkout** in a fresh clone, to catch anything that relies on the old path outside the repository:

   ```sh
   # builds and loads every image under the new prefix, the nightly harness images included
   HARNESS_IMAGES="$(hack/gen-harness-catalog.py images)" hack/kind/bootstrap.sh
   make e2e-full             # about 8h40
   ```

   The plan's exit criterion for M25 is this run staying green.
4. **Update external references:** CI configuration, the Helm repository index if the chart is published, and README badges.
5. **Keep the old import path working for a release (optional).** Leave a stub module at the old path whose README points at the new one. Go has no import redirects, so downstream importers must update; there is no way to make it transparent.

## Verified

The real move to `github.com/intutic/agent-idp` with image prefix `ghcr.io/intutic` passed every check above on 2026-09-20, as a dry run and again on apply: 172 files rewritten for the module path, 24 for the image prefix. (An earlier dry run to a `github.com/agentidp/agent-idp` placeholder passed the same checks.) API groups (`platform.agentidp.io`) and labels are deliberately untouched: they are Kubernetes API identity, not the Go module, and changing them would be a breaking API migration of its own.
