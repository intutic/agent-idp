# harness-opencode: OpenCode (opencode-ai, MIT), an Agent Client Protocol agent (`opencode acp`),
# on the ACP family's base image. Build context is images/:
#   docker build -f images/harness-opencode/Dockerfile --build-arg OPENCODE_VERSION=1.19.4 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG OPENCODE_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "opencode-ai@${OPENCODE_VERSION}" && npm cache clean --force
# OpenCode reads its model from its config file, so the adapter renders one per conversation: the
# platform's model as an OpenAI-compatible provider, no update checks or sharing (the sandbox has no
# route out), every permission granted (the sandbox contains the agent).
COPY harness-opencode/opencode.json.tmpl /etc/agentidp/opencode.json.tmpl
USER 65532:65532
ENV ACP_COMMAND="opencode acp" ACP_SYSTEM_FILE=AGENTS.md ACP_HARNESS_NAME=harness-opencode \
    ACP_CONFIG_TEMPLATE=/etc/agentidp/opencode.json.tmpl ACP_CONFIG_PATH=~/.config/opencode/opencode.json \
    OPENCODE_DISABLE_AUTOUPDATE=true OPENCODE_DISABLE_LSP_DOWNLOAD=true
