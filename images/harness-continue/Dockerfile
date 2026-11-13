# harness-continue: Continue's CLI (@continuedev/cli, `cn`, Apache-2.0) in print mode, one run per
# turn (images/harness-continue/main.py). On the ACP family's base image for its Node and
# arc-shim; its own adapter replaces the ACP one. Build context is images/:
#   docker build -f images/harness-continue/Dockerfile --build-arg CONTINUE_CLI_VERSION=1.5.47 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG CONTINUE_CLI_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@continuedev/cli@${CONTINUE_CLI_VERSION}" && npm cache clean --force
COPY harness-continue/main.py /app/main.py
USER 65532:65532
