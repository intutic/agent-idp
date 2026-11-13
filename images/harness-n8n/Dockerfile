# harness-n8n: n8n (Sustainable Use License: an image may not be published, so the class ships
# disabled and you build it yourself, docs/guides/byo-harness.md), its AI Agent workflow
# (workflow.json) driven by images/harness-n8n/main.py on arc-shim. On the ACP family's base image
# for its Node 24, Python and arc-shim. Build context is images/.
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG N8N_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g --no-audit --no-fund "n8n@${N8N_VERSION}" && npm cache clean --force
COPY harness-n8n/main.py /app/main.py
COPY harness-n8n/workflow.json /app/workflow.json
USER 65532:65532
