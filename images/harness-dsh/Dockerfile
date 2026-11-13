# harness-dsh: DeepSeek Harness's CLI (@deepseek-ai/dsh, MIT), its headless profile, one run per
# turn (images/harness-dsh/main.py). On the ACP family's base image for its Node and arc-shim; its
# own adapter replaces the ACP one. Build context is images/:
#   docker build -f images/harness-dsh/Dockerfile --build-arg DSH_VERSION=0.2.1-rc.2 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG DSH_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@deepseek-ai/dsh@${DSH_VERSION}" && npm cache clean --force
COPY harness-dsh/main.py harness-dsh/agentidp-gate.mjs /app/
USER 65532:65532
