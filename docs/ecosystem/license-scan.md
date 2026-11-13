# Licence scan, 2026-11-13

A full scan of everything this project would publish, checked against the
[CNCF allowlist](https://github.com/cncf/foundation/blob/main/policies-guidance/allowed-third-party-license-policy.md)
and the Governing Board's [approved exceptions](https://exceptions.cncf.io/). It replaces the
2026-10-20 scan, which covered 10 harness images; the catalog now has 48.

## What was scanned, and how

- **Go code:** go-licenses v2.0.1 `report ./...` in each of the 9 Go modules (the root module, the
  6 under `images/`, `sdk/go/arc` and `sdk/go/arc/cmd/arc-kagent-bridge`).
- **Every image this project builds for publishing:** the 42 publishable harness-catalog images
  (every image in `hack/harness-catalog.yaml` without `publishable: false`, built from this
  checkout with the pins in `hack/versions.env`), and the 15 platform images (controller,
  connector, guardian, gateway-extproc, usage-ingest, sandbox-server, sandbox-exec, memory-mcp,
  a2acaller, nemo-shim, arc-kagent-bridge, model-onboard, intutic-gates, intutic-proxy,
  openrl-server). Each got a syft 1.57.1 SBOM: 3,440 distinct non-OS packages (Python, npm, Go
  modules and Rust crates compiled into binaries, and loose binaries).
- **Licences the SBOM lacked** were looked up on deps.dev, then by hand from the package's PyPI
  classifiers, npm metadata or upstream LICENSE file. A package inside another package (an
  OpenClaw extension, a polyfill's sub-entry) takes its enclosing package's licence.
- **Not scanned:** the six images this project does not publish (Claude Code, Cursor, Copilot,
  Antigravity, n8n, Open WebUI) and `images/unsloth-finetune` (the chart's `unslothReal` is off
  with no image: you build it). The third-party images the chart installs (LiteLLM, Dex, Milvus,
  the OpenTelemetry Collector, Presidio, Postgres with pgvector, rclone) are pulled unmodified
  from their publishers; their licences are in [the application draft](cncf-sandbox-application.md).

## Results

**Go code: all allowlisted.** 222 packages: Apache-2.0 (88), BSD-3-Clause (73), MIT (39), MIT-0
(9, `github.com/segmentio/asm` v1.2.1), ISC (2), BSD-2-Clause (2), and this project's own 9.

**Images: 3,351 of the 3,440 packages are allowlisted.** Of the rest:

| | Packages | What happens |
|---|---|---|
| Covered by a blanket exception | certifi (MPL-2.0); `@img/sharp-libvips-*` (LGPL) | nothing to do |
| Fixed in this round | Open WebUI; `lmnr-claude-code-proxy` | see below |
| Needs a decision | SWE-agent's `bashlex` (GPL-3.0-or-later); Cline's `@sap/xssec` and `@sap/xsenv` (SAP Developer License) | see below |
| Needs an exception, or the image unpublished | 72 packages (62 names) in 23 images, below | see below |
| Base-image runtimes | the npm that ships with Node.js, and its dependencies | not counted, below |

OS packages are not counted. The Python images are on Debian 13 or Debian 12 slim, with 87 or
88 packages, and the Go images are on distroless, with 6. The allowlist policy covers code in the
repository and dependencies retrieved at build time. It says nothing about base images, which are
pulled unmodified.

### Fixed in this round

- **Open WebUI** is now off by default, and the project does not publish its image. Its licence
  is BSD-3-Clause plus a clause that keeps its branding, and it is not on the allowlist. You
  build the image yourself, as for Claude Code (`publishable: false` in the catalog;
  [byo-harness.md](../guides/byo-harness.md)).
- **OpenHands:** `lmnr-claude-code-proxy` is no longer in the image. Its licence is "all rights
  reserved". It arrived through `openhands-sdk` → `lmnr` (Apache-2.0, the SDK's tracing), and
  only lmnr's Claude Agent SDK instrumentation imports it, which OpenHands never loads. The image
  uninstalls it after the install. It still passes the conformance checker.

### Needs a decision

- **SWE-agent (`harness-sweagent`)** carries `bashlex` 0.18, under GPL-3.0-or-later. SWE-ReX,
  SWE-agent's runtime, needs it to run commands, so it cannot be dropped. The CNCF seldom grants
  GPL exceptions. The likely answer is the Open WebUI treatment: off by default and built by the
  adopter.
- **Cline (`harness-cline`)** carries `@sap/xssec` 4.16.0 and `@sap/xsenv` 6.2.2, under the SAP
  Developer License Agreement, which is proprietary. They arrive through Cline's SAP AI Core
  provider: `@jerome-benoit/sap-ai-provider` → `@sap-ai-sdk/*` → `@sap-cloud-sdk/connectivity`.
  There are two options:
  - Remove them from the image. This is untested: Cline might load the provider at startup.
  - Ship the image as build-it-yourself.

### Needs an exception, or the image unpublished

These are third-party packages that the frameworks and CLIs install. Each one would need a CNCF
exception request, unless its image ships as build-it-yourself. Most of the licences are
permissive or weak copyleft.

| Licence | Packages | Images |
|---|---|---|
| MPL-2.0 | tqdm, orjson (part), pathspec, bidict, web-push, `@ubjs/*`, `@trycua/cua-driver-*`, `@deepseek-ai/libreoffice-kit*`; in uv's binary, `astral-pubgrub`, `astral-version-ranges`, `option-ext`, `priority-queue` (LGPL-3.0-or-later OR MPL-2.0) | aider, crewai, dsh, googleadk, hermes, langchain, langgraph, model-onboard, openclaw, openhands, openrl-server, smolagents, strands, sweagent |
| LGPL | func-timeout (LGPL-2.1, from openhands-tools); autocommand (LGPL-3.0, vendored inside setuptools) | openhands, openrl-server |
| Unlicense | filelock, email-validator, fast-sha256, tweetnacl, `github.com/thlib/go-timezone-local` | agentico, aider, dsh, openclaw, openhands, pi, trueforge |
| BlueOak-1.0.0 | isaacs's packages: lru-cache, minimatch, glob, tar, minipass, yallist and others | aisdkworkflow, eve, mastra, openclaw, pi, trueforge |
| CNRI-Python (with Apache-2.0) | regex | aider, autogen, crewai, googleadk, langchain, langgraph, msagentframework, openhands, openrl-server, pydanticai, sweagent |
| CC0-1.0 (in part) | numpy, `@speed-highlight/core`, spdx-license-ids | crewai, eve, openclaw, sweagent |
| Unicode-3.0, CDLA-Permissive-2.0 | the ICU4X crates and webpki-root-certs, in uv's binary | crewai |
| Artistic-2.0, CC-BY-3.0 | npm and spdx-exceptions, which OpenClaw bundles | openclaw |
| Not itemized | pypdfium2, which bundles PDFium's third-party libraries | crewai |

Every other image has no package outside the allowlist: 20 harness images and 13 platform images.

### Base-image runtimes (not counted)

Each image based on `node:*-slim` carries the npm that ships with Node.js. npm is under
Artistic-2.0, and its dependencies under BlueOak-1.0.0, CC-BY-3.0 and CC0-1.0. This affects the
TypeScript harnesses, the ACP-family CLIs and intutic-gates. The Python images likewise carry the
python.org runtime (PSF-2.0). These come with the base image, like the OS packages. If the
foundation counts them, the fix is to delete npm from the final image, which no harness uses at
run time.

## Re-running it

Build the images (`hack/build-harness-images.sh`, plus the platform images). Then, for each image:

```bash
syft -q docker:ghcr.io/intutic/harness-<name>:dev -o syft-json=<name>.json
```

Next, classify every non-OS artifact. Use its SBOM licences; if there are none, look it up on
deps.dev (`https://api.deps.dev/v3/systems/{pypi|npm|go|cargo}/packages/<name>/versions/<v>`).
Check the result against the allowlist and against <https://exceptions.cncf.io/exceptions.json>.
Last, run `go-licenses report ./...` in each Go module.
