# harness-roocode: Roo Code's CLI (RooCodeInc/Roo-Code apps/cli, Apache-2.0; the project is archived,
# and its CLI was never published to npm), from its last GitHub release tarball, checked against
# the SHA-256 pinned in hack/versions.env. On the ACP family's base image for its Node and
# arc-shim; its own adapter (images/harness-roocode/main.py) replaces the ACP one. Build context
# is images/:
#   docker build -f images/harness-roocode/Dockerfile --build-arg ROO_CLI_VERSION=0.1.17 \
#     --build-arg ROO_CLI_SHA256_ARM64=... --build-arg ROO_CLI_SHA256_X64=... images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG ROO_CLI_VERSION
ARG ROO_CLI_SHA256_ARM64
ARG ROO_CLI_SHA256_X64
ARG TARGETARCH
USER root
# The release tarball, its dependencies installed as Roo's own install script does, and its ripgrep
# where the extension looks for it.
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    set -eu; case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      arm64) platform=linux-arm64 sum="${ROO_CLI_SHA256_ARM64}" ;; \
      amd64) platform=linux-x64 sum="${ROO_CLI_SHA256_X64}" ;; \
      *) echo "no Roo CLI release for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    apt-get update && apt-get install -y --no-install-recommends curl && rm -rf /var/lib/apt/lists/*; \
    curl -fsSL -o /tmp/roo.tar.gz "https://github.com/RooCodeInc/Roo-Code/releases/download/cli-v${ROO_CLI_VERSION}/roo-cli-${platform}.tar.gz"; \
    echo "${sum}  /tmp/roo.tar.gz" | sha256sum -c -; \
    mkdir -p /opt/roo && tar -xzf /tmp/roo.tar.gz -C /opt/roo --strip-components=1 && rm /tmp/roo.tar.gz; \
    cd /opt/roo && npm install --omit=dev --no-fund --no-audit && npm cache clean --force; \
    mkdir -p node_modules/@vscode/ripgrep/bin && cp bin/rg node_modules/@vscode/ripgrep/bin/rg; \
    ln -s /opt/roo/bin/roo /usr/local/bin/roo
COPY harness-roocode/main.py /app/main.py
USER 65532:65532
