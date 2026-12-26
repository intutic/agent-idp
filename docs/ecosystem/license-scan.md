# Licence scan, 2026-11-13

A full scan of everything this project would publish, checked against the
[CNCF allowlist](https://github.com/cncf/foundation/blob/main/policies-guidance/allowed-third-party-license-policy.md)
and the Governing Board's [approved exceptions](https://exceptions.cncf.io/). It replaces the
2026-10-20 scan, which covered 10 harness images; the catalog now has 48.

## Summary

- **Go code:** all allowlisted.
- **Images published:** 55 (40 harness images, 15 platform images). They hold 3,114 non-OS
  packages, and 3,036 of them are allowlisted. certifi and sharp's libvips are covered by blanket
  exceptions.
- **Still to settle: 71 packages (61 names) in 22 images.** These are third-party packages that
  the frameworks and CLIs install, under licences outside the allowlist. Most are permissive or
  weak copyleft: MPL-2.0 (for example tqdm and orjson), the Unlicense, BlueOak-1.0.0, and the
  CNRI-Python terms of the `regex` package. For each, the maintainers either file a CNCF
  exception request or ship that image unpublished, as for the eight below.
  [Every one is listed by image](#appendix-every-package-to-settle-by-image).
- **Nothing to settle in 33 images:** 20 harness images and 13 platform images, which is every
  platform image except model-onboard and openrl-server.
- **Shipped build-it-yourself (not published):** 8 harness images, whose classes ship off with no
  image.
  - Claude Code, Cursor, Copilot and Antigravity: proprietary CLIs.
  - n8n: Sustainable Use License.
  - Open WebUI: BSD-3-Clause plus a branding clause.
  - SWE-agent: GPL-3.0 `bashlex`.
  - Cline: SAP's proprietary packages.

### Allowlist change, 2026-12-07

CNCF added **Unicode-3.0** and **CDLA-Permissive-2.0** to the allowlist. That settles 20 packages,
all of them crates in crewai's `uv` binary (the ICU4X crates, `unicode-ident` and
`webpki-root-certs`). Counting each name and version once, the appendix goes from 72 packages to
**52 (41 names), still in 23 images**. CNCF's exceptions list was read again on 2026-12-26: none of
the 52 has a blanket exception. `pathspec` has one, for the oscal-compass project only.

The counts elsewhere on this page are the scan's own, from before the change. The images have not
been scanned again since; pins that moved later are in `git log -- hack/versions.env images`.

### Added 2026-11-15: harbor-runner

`images/harbor-runner` (Harbor at `HARBOR_VERSION` with the platform's environment plug-in,
[harbor.md](../guides/harbor.md)) joins the platform images: syft 1.57.1, 128 non-OS packages.

- **Allowlisted:** 120, among them Harbor itself (Apache-2.0), the plug-in (Apache-2.0, this
  project's), LiteLLM (MIT), boto3 (Apache-2.0) and CPython (PSF-2.0). Three licences syft lacked
  were read from the packages' own LICENSE files: fastuuid and Jinja2 (BSD-3-Clause), tokenizers
  (Apache-2.0).
- **Blanket exception:** certifi (MPL-2.0).
- **To settle: 4 packages, all already listed for other images.** They are Harbor's own
  requirements, so they stay: `pathspec` (MPL-2.0, Harbor), `regex` (Apache-2.0 AND CNRI-Python,
  through tiktoken), `tqdm` (MPL-2.0 AND MIT, through huggingface_hub and fsspec) and
  `email-validator` (Unlicense, through pydantic's e-mail extra and FastAPI). The image follows the
  same rule as the 22 below: an exception request, or build-it-yourself.

### Added 2026-11-16: puter-model-adapter and puter-mcp

`images/puter-model-adapter` and `images/puter-mcp` ([puter.md](../guides/puter.md)) join the
platform images: syft 1.57.1, go-licenses v2.0.1. Each is this project's own Go module (Apache-2.0)
on the standard library only (Go 1.26, BSD-3-Clause), on distroless with its 6 OS packages: nothing
to settle. Puter itself (AGPL-3.0-only) is not distributed: its install runs upstream's image.

The totals below are the 2026-11-13 scan's; with harbor-runner, puter-model-adapter and puter-mcp,
58 images and 75 packages to settle in 23 images.

## What was scanned, and how

- **Go code:** go-licenses v2.0.1 `report ./...` in each of the 9 Go modules (the root module, the
  6 under `images/`, `sdk/go/arc` and `sdk/go/arc/cmd/arc-kagent-bridge`).
- **Every image this project publishes:** the 40 harness-catalog images without
  `publishable: false` in `hack/harness-catalog.yaml`, built from this checkout with the pins in
  `hack/versions.env`, and the 15 platform images (controller, connector, guardian,
  gateway-extproc, usage-ingest, sandbox-server, sandbox-exec, memory-mcp, a2acaller, nemo-shim,
  arc-kagent-bridge, model-onboard, intutic-gates, intutic-proxy, openrl-server). Each got a syft
  1.57.1 SBOM listing its Python and npm packages, the Go modules and Rust crates compiled into
  its binaries, and its loose binaries.
- **Licences the SBOM lacked** were looked up on deps.dev, then by hand from the package's PyPI
  classifiers, npm metadata or upstream LICENSE file. A package inside another package (an
  OpenClaw extension, a polyfill's sub-entry) takes its enclosing package's licence.
- **Not counted:**
  - The eight build-it-yourself images. SWE-agent and Cline were scanned before they were taken
    out of the published set; their findings are below.
  - `images/unsloth-finetune`: the chart's `unslothReal` is off and has no image, so you build it.
  - `images/vllm-aibrix-kvcache`: a ServingClass's `kvCache.engineImage`, which the chart does not
    set, so you build it: vLLM's image (Apache-2.0) plus AIBrix's `aibrix-kvcache` (Apache-2.0),
    compiled from its source.
  - The third-party images the chart installs, which are pulled unmodified from their publishers:
    LiteLLM, Dex, Milvus, the OpenTelemetry Collector, Presidio, Postgres with pgvector, rclone.
    Their licences are in [the application draft](cncf-sandbox-application.md).
  - OS packages. The policy covers code in the repository and dependencies retrieved at build
    time, and says nothing about base images. The Python and Node images are on Debian 12 or 13
    slim, with 87 or 88 packages, and the Go images are on distroless, with 6.

## Results

**Go code: all allowlisted.** 222 packages: Apache-2.0 (88), BSD-3-Clause (73), MIT (39), MIT-0
(9, `github.com/segmentio/asm` v1.2.1), ISC (2), BSD-2-Clause (2), and this project's own 9.

**Images:**

| | Packages | Status |
|---|---|---|
| Allowlisted | 3,036 of 3,114 | nothing to do |
| Blanket exception | certifi (MPL-2.0); `@img/sharp-libvips-*` (LGPL) | nothing to do |
| Settled 2026-11-13 | Open WebUI, SWE-agent's `bashlex`, Cline's SAP packages, OpenHands' `lmnr-claude-code-proxy`, Node.js's bundled npm | below |
| To settle | 71 packages (61 names) in 22 images | [appendix](#appendix-every-package-to-settle-by-image) |

### Settled on 2026-11-13

- **Open WebUI** (BSD-3-Clause plus a clause that keeps its branding): the image is no longer
  published. The class is off by default, and you build the image yourself.
- **SWE-agent** carries `bashlex` 0.18 (GPL-3.0-or-later). SWE-ReX, SWE-agent's runtime, needs it
  to run commands, so it cannot be dropped. The image is no longer published.
- **Cline** carries `@sap/xssec` 4.16.0 and `@sap/xsenv` 6.2.2 (SAP Developer License Agreement,
  proprietary). They arrive through its SAP AI Core provider: `@jerome-benoit/sap-ai-provider` →
  `@sap-ai-sdk/*` → `@sap-cloud-sdk/connectivity`. The image is no longer published.
- **OpenHands:** `lmnr-claude-code-proxy` ("all rights reserved") is no longer in the image. It
  arrived through `openhands-sdk` → `lmnr` (Apache-2.0, the SDK's tracing), and only lmnr's Claude
  Agent SDK instrumentation imports it, which OpenHands never loads. The image uninstalls it after
  the install, and it still passes the conformance checker.
- **Node.js's bundled npm** (Artistic-2.0, its dependencies under BlueOak-1.0.0, CC-BY-3.0 and
  CC0-1.0) is no longer in any image.
  - The Node images now start from `debian:bookworm-slim` plus the `node` binary.
    `node:*-bookworm-slim` is exactly that Debian, with the same packages, plus npm, corepack and
    yarn.
  - A build step that installs packages bind-mounts npm from the node image, so no layer carries
    it.
  - Nothing runs npm at run time. All 20 rebuilt harness images pass the conformance checker
    with `ARC_INTUTIC=1 ARC_STRICT=1`, which also exercises the rebuilt intutic-gates image.

For the build-it-yourself images: [byo-harness.md](../guides/byo-harness.md) shows how to build
one, and `publishable: false` in the catalog keeps CI from pushing it.

### To settle: by licence

| Licence | Packages | Images |
|---|---|---|
| MPL-2.0 | tqdm (with MIT), orjson (with Apache-2.0 OR MIT), pathspec, web-push, `@ubjs/*`, `@trycua/cua-driver-*` (with MIT), `@deepseek-ai/libreoffice-kit*`; in uv's binary, `astral-pubgrub`, `astral-version-ranges`, `option-ext`, `priority-queue` (LGPL-3.0-or-later OR MPL-2.0) | aider, crewai, dsh, googleadk, hermes, langchain, langgraph, model-onboard, openclaw, openhands, openrl-server, smolagents, strands |
| LGPL | func-timeout (LGPL-2.1, from openhands-tools); autocommand (LGPL-3.0, vendored inside setuptools) | openhands, openrl-server |
| Unlicense | filelock, email-validator, fast-sha256, tweetnacl, `github.com/thlib/go-timezone-local` | agentico, aider, dsh, openclaw, openhands, pi, trueforge |
| BlueOak-1.0.0 | isaacs's packages: lru-cache, minimatch, glob, tar, minipass, yallist, graceful-fs and others | aisdkworkflow, eve, mastra, openclaw, pi, trueforge |
| CNRI-Python (with Apache-2.0) | regex | aider, autogen, crewai, googleadk, langchain, langgraph, msagentframework, openhands, openrl-server, pydanticai |
| CC0-1.0 (in part) | numpy, `@speed-highlight/core`, spdx-license-ids | crewai, eve, openclaw |
| Unicode-3.0, CDLA-Permissive-2.0 | the ICU4X crates and webpki-root-certs, in uv's binary | crewai |
| Artistic-2.0, CC-BY-3.0 | npm and spdx-exceptions, which OpenClaw installs as its own dependencies | openclaw |
| Not itemized | pypdfium2, which bundles PDFium's third-party libraries | crewai |

The cheapest moves, if the maintainers want fewer exception requests:
- **crewai** has 29 of the appendix's 99 rows. 24 of them are crates compiled into the `uv` binary,
  which crewai's own dependencies install from PyPI. If the harness runs without it (untested),
  uninstalling `uv` after the install would take them out.
- **openclaw** carries a second npm of its own as a dependency.
- **regex** and **tqdm** each appear in about ten images.
- Otherwise, each image ships build-it-yourself like the eight above.

## Re-running it

Build the images (`hack/build-harness-images.sh`, plus the platform images). Then, for each image:

```bash
syft -q docker:ghcr.io/intutic/harness-<name>:dev -o syft-json=<name>.json
```

Next, classify every non-OS artifact. Use its SBOM licences; if there are none, look it up on
deps.dev (`https://api.deps.dev/v3/systems/{pypi|npm|go|cargo}/packages/<name>/versions/<v>`).
Check the result against the allowlist and against <https://exceptions.cncf.io/exceptions.json>.
Last, run `go-licenses report ./...` in each Go module.

## Appendix: every package to settle, by image

The 71 packages (61 names) in the 22 published images that hold a package outside the allowlist
and not under a blanket exception. A package used by several images is listed under each of them.

| Image | Package | Version | Kind | Licence |
|---|---|---|---|---|
| `agentico` | `github.com/thlib/go-timezone-local` | v0.0.0-20210907160436-ef149e42d28e | Go module | Unlicense |
| `aider` | `filelock` | 3.20.3 | PyPI | Unlicense |
|  | `orjson` | 3.11.7 | PyPI | MPL-2.0 AND (Apache-2.0 OR MIT) |
|  | `pathspec` | 1.0.4 | PyPI | MPL-2.0 |
|  | `regex` | 2026.1.15 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tqdm` | 4.67.3 | PyPI | MPL-2.0 AND MIT |
| `aisdkworkflow` | `graceful-fs` | 4.2.12 | npm | BlueOak-1.0.0 |
|  | `isexe` | 4.0.0 | npm | BlueOak-1.0.0 |
|  | `minimatch` | 10.2.6 | npm | BlueOak-1.0.0 |
| `autogen` | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
| `crewai` | `astral-pubgrub` | 0.6.0 | Rust crate (in uv) | MPL-2.0 |
|  | `astral-version-ranges` | 0.2.1 | Rust crate (in uv) | MPL-2.0 |
|  | `icu_collections` | 2.1.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_locale_core` | 2.1.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_normalizer` | 2.1.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_normalizer_data` | 2.1.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_properties` | 2.1.2 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_properties_data` | 2.1.2 | Rust crate (in uv) | Unicode-3.0 |
|  | `icu_provider` | 2.1.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `litemap` | 0.8.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `numpy` | 2.5.4 | PyPI | BSD-3-Clause AND 0BSD AND MIT AND Zlib AND CC0-1.0 |
|  | `option-ext` | 0.2.0 | Rust crate (in uv) | MPL-2.0 |
|  | `orjson` | 3.13.0 | PyPI | MPL-2.0 AND (Apache-2.0 OR MIT) |
|  | `potential_utf` | 0.1.4 | Rust crate (in uv) | Unicode-3.0 |
|  | `priority-queue` | 2.7.0 | Rust crate (in uv) | LGPL-3.0-or-later OR MPL-2.0 |
|  | `pypdfium2` | 5.15.2 | PyPI | BSD-3-Clause, Apache-2.0, dependency licenses |
|  | `regex` | 2026.1.15 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tinystr` | 0.8.2 | Rust crate (in uv) | Unicode-3.0 |
|  | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
|  | `unicode-ident` | 1.0.24 | Rust crate (in uv) | Unicode-3.0 AND (Apache-2.0 OR MIT) |
|  | `webpki-root-certs` | 1.0.8 | Rust crate (in uv) | CDLA-Permissive-2.0 |
|  | `writeable` | 0.6.2 | Rust crate (in uv) | Unicode-3.0 |
|  | `yoke` | 0.8.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `yoke-derive` | 0.8.1 | Rust crate (in uv) | Unicode-3.0 |
|  | `zerofrom` | 0.1.6 | Rust crate (in uv) | Unicode-3.0 |
|  | `zerofrom-derive` | 0.1.6 | Rust crate (in uv) | Unicode-3.0 |
|  | `zerotrie` | 0.2.3 | Rust crate (in uv) | Unicode-3.0 |
|  | `zerovec` | 0.11.5 | Rust crate (in uv) | Unicode-3.0 |
|  | `zerovec-derive` | 0.11.2 | Rust crate (in uv) | Unicode-3.0 |
| `dsh` | `@deepseek-ai/libreoffice-kit` | 0.1.5 | npm | MPL-2.0 |
|  | `@deepseek-ai/libreoffice-kit-wasm` | 0.1.5 | npm | MPL-2.0 |
|  | `fast-sha256` | 1.3.0 | npm | Unlicense |
| `eve` | `@speed-highlight/core` | 1.2.24 | npm | CC0-1.0 |
|  | `glob` | 13.0.6 | npm | BlueOak-1.0.0 |
| `googleadk` | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `harbor-runner` | `email-validator` | 2.4.0 | PyPI | Unlicense |
|  | `pathspec` | 1.1.1 | PyPI | MPL-2.0 |
|  | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `hermes` | `pathspec` | 1.1.1 | PyPI | MPL-2.0 |
|  | `tqdm` | 4.70.0 | PyPI | MPL-2.0 AND MIT |
| `langchain` | `orjson` | 3.13.0 | PyPI | MPL-2.0 AND (Apache-2.0 OR MIT) |
|  | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
| `langgraph` | `orjson` | 3.13.0 | PyPI | MPL-2.0 AND (Apache-2.0 OR MIT) |
|  | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
| `mastra` | `@isaacs/ttlcache` | 2.1.5 | npm | BlueOak-1.0.0 |
|  | `lru-cache` | 11.5.3 | npm | BlueOak-1.0.0 |
| `msagentframework` | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
| `openclaw` | `@trycua/cua-driver-linux-arm64-gnu` | 0.32.0 | npm | MIT AND MPL-2.0 |
|  | `@ubjs/core` | 0.31.0-3 | npm | MPL-2.0 |
|  | `@ubjs/node` | 0.31.0-3 | npm | MPL-2.0 |
|  | `@ubjs/node-linux-arm64-gnu` | 0.31.0-3 | npm | MPL-2.0 |
|  | `chownr` | 3.0.0 | npm | BlueOak-1.0.0 |
|  | `common-ancestor-path` | 2.0.0 | npm | BlueOak-1.0.0 |
|  | `fast-sha256` | 1.3.0 | npm | Unlicense |
|  | `glob` | 13.0.6 | npm | BlueOak-1.0.0 |
|  | `isexe` | 4.0.0 | npm | BlueOak-1.0.0 |
|  | `lru-cache` | 11.5.2 | npm | BlueOak-1.0.0 |
|  | `lru-cache` | 11.5.3 | npm | BlueOak-1.0.0 |
|  | `minimatch` | 10.2.5 | npm | BlueOak-1.0.0 |
|  | `minimatch` | 10.2.6 | npm | BlueOak-1.0.0 |
|  | `minipass` | 7.1.3 | npm | BlueOak-1.0.0 |
|  | `minipass-flush` | 1.0.6 | npm | BlueOak-1.0.0 |
|  | `npm` | 12.2.0 | npm | Artistic-2.0 |
|  | `path-scurry` | 2.0.2 | npm | BlueOak-1.0.0 |
|  | `spdx-exceptions` | 2.5.0 | npm | CC-BY-3.0 |
|  | `spdx-license-ids` | 3.0.23 | npm | CC0-1.0 |
|  | `tar` | 7.5.22 | npm | BlueOak-1.0.0 |
|  | `web-push` | 3.6.7 | npm | MPL-2.0 |
|  | `yallist` | 5.0.0 | npm | BlueOak-1.0.0 |
| `openhands` | `email-validator` | 2.3.0 | PyPI | Unlicense |
|  | `func-timeout` | 4.3.5 | PyPI | LGPL-2.1 |
|  | `orjson` | 3.13.0 | PyPI | MPL-2.0 AND (Apache-2.0 OR MIT) |
|  | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `pi` | `fast-sha256` | 1.3.0 | npm | Unlicense |
|  | `graceful-fs` | 4.2.12 | npm | BlueOak-1.0.0 |
|  | `lru-cache` | 11.5.3 | npm | BlueOak-1.0.0 |
|  | `minimatch` | 10.2.6 | npm | BlueOak-1.0.0 |
| `pydanticai` | `regex` | 2026.11.9 | PyPI | Apache-2.0 AND CNRI-Python |
| `smolagents` | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `strands` | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `trueforge` | `chownr` | 3.0.0 | npm | BlueOak-1.0.0 |
|  | `lru-cache` | 11.5.3 | npm | BlueOak-1.0.0 |
|  | `minipass` | 7.1.3 | npm | BlueOak-1.0.0 |
|  | `tar` | 7.5.23 | npm | BlueOak-1.0.0 |
|  | `tweetnacl` | 1.0.3 | npm | Unlicense |
|  | `yallist` | 5.0.0 | npm | BlueOak-1.0.0 |
| `model-onboard` | `tqdm` | 4.70.1 | PyPI | MPL-2.0 AND MIT |
| `openrl-server` | `autocommand` | 2.2.2 | PyPI | LGPL-3.0 |
|  | `regex` | 2026.5.9 | PyPI | Apache-2.0 AND CNRI-Python |
|  | `tqdm` | 4.68.1 | PyPI | MPL-2.0 AND MIT |
