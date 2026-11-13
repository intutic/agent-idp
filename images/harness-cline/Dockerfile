# harness-cline: the Cline CLI (cline, Apache-2.0), the agent of Cline's VS Code extension headless,
# in print mode (images/harness-cline/main.py says why not its ACP mode). On the ACP family's base
# image for its Node and arc-shim; its own adapter replaces the ACP one. Build context is images/:
#   docker build -f images/harness-cline/Dockerfile --build-arg CLINE_VERSION=3.0.73 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG CLINE_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "cline@${CLINE_VERSION}" && npm cache clean --force
COPY harness-cline/main.py /app/main.py
USER 65532:65532
