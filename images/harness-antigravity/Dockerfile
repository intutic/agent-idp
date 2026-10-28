# harness-antigravity: Google's Antigravity CLI (proprietary: this image is built locally and
# never published) on arc-shim, on the platform's Gemini route. Build context is images/:
#   docker build -f images/harness-antigravity/Dockerfile --build-arg AGY_CLI_VERSION=... images
# The tarball is the one Antigravity's installer fetches for the release (its manifest's url),
# checked against the manifest's SHA-512. Versions are pinned from hack/versions.env by the
# caller (bootstrap, CI, make images).
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:24-bookworm-slim AS node
FROM python:3.12-slim
# Node, for Intutic's hook gate for Antigravity (antigravity-cli-check.js), which Antigravity runs
# with `node` under a policy whose tool-call gates cover its own tools.
COPY --from=node /usr/local/bin/node /usr/local/bin/node
ARG AGY_CLI_VERSION
ARG AGY_CLI_BUILD
ARG AGY_CLI_SHA512_ARM64
ARG AGY_CLI_SHA512_AMD64
RUN set -eu; \
    case "$(dpkg --print-architecture)" in \
      arm64) dir=linux-arm; file=cli_linux_arm64; sum="${AGY_CLI_SHA512_ARM64}" ;; \
      amd64) dir=linux-x64; file=cli_linux_x64; sum="${AGY_CLI_SHA512_AMD64}" ;; \
      *) echo "unsupported architecture" >&2; exit 1 ;; \
    esac; \
    python3 -c "import sys, urllib.request; urllib.request.urlretrieve(sys.argv[1], '/tmp/agy.tar.gz')" \
      "https://storage.googleapis.com/antigravity-public/antigravity-cli/${AGY_CLI_VERSION}-${AGY_CLI_BUILD}/${dir}/${file}.tar.gz"; \
    echo "${sum}  /tmp/agy.tar.gz" | sha512sum -c -; \
    tar -xzf /tmp/agy.tar.gz -C /usr/local/bin antigravity; \
    ln -s antigravity /usr/local/bin/agy; \
    rm /tmp/agy.tar.gz; \
    antigravity --version
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-antigravity/main.py /app/main.py
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN useradd --uid 65532 --no-create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
