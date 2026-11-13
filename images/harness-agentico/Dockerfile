# harness-agentico: DoorDash's Agentic Orchestrator (doordash-oss/agentic-orchestrator, Apache-2.0),
# its `agentico` server from the release tarball checked against the SHA-256 pinned in
# hack/versions.env, with OpenCode as its provider. On the ACP family's base image for its Node,
# git and arc-shim; its own adapter (images/harness-agentico/main.py) drives the server's
# supervisor. Build context is images/.
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG AGENTICO_VERSION
ARG AGENTICO_SHA256_ARM64
ARG AGENTICO_SHA256_AMD64
ARG OPENCODE_VERSION
ARG TARGETARCH
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    set -eu; arch="${TARGETARCH:-$(dpkg --print-architecture)}"; case "$arch" in \
      arm64) sum="${AGENTICO_SHA256_ARM64}" ;; \
      amd64) sum="${AGENTICO_SHA256_AMD64}" ;; \
      *) echo "no agentico release for $arch" >&2; exit 1 ;; \
    esac; \
    apt-get update && apt-get install -y --no-install-recommends curl && rm -rf /var/lib/apt/lists/*; \
    curl -fsSL -o /tmp/agentico.tar.gz \
      "https://github.com/doordash-oss/agentic-orchestrator/releases/download/v${AGENTICO_VERSION}/agentic-orchestrator_${AGENTICO_VERSION}_linux_${arch}.tar.gz"; \
    echo "${sum}  /tmp/agentico.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/agentico.tar.gz -C /usr/local/bin agentico && rm /tmp/agentico.tar.gz; \
    npm install -g "opencode-ai@${OPENCODE_VERSION}" && npm cache clean --force
COPY harness-agentico/main.py /app/main.py
USER 65532:65532
