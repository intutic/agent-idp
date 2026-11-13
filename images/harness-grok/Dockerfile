# harness-grok: Grok Build (@xai-official/grok, Apache-2.0), xAI's coding agent, an Agent Client
# Protocol agent (`grok agent stdio`) on an OpenAI-compatible model, on the ACP family's base image.
# Build context is images/:
#   docker build -f images/harness-grok/Dockerfile --build-arg GROK_BUILD_VERSION=1.0.70 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG GROK_BUILD_VERSION
USER root
# Its postinstall copies the binary into root's view of ~/.grok as well: the copy goes.
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@xai-official/grok@${GROK_BUILD_VERSION}" && npm cache clean --force && rm -rf /home/harness/.grok
# Grok Build's config, rendered per conversation: the platform's model as a custom model on the
# chat completions API for every role (its key the platform's placeholder, in
# AGENTIDP_GROK_API_KEY: the guardian holds the real one), the bound tools as its one MCP server,
# no auto-update (the sandbox has no route out). Tools are approved on the command line (the
# sandbox contains the agent).
COPY harness-grok/config.toml.tmpl /etc/agentidp/grok-config.toml.tmpl
USER 65532:65532
ENV ACP_COMMAND="grok agent --always-approve stdio" ACP_SYSTEM_FILE=AGENTS.md ACP_HARNESS_NAME=harness-grok \
    ACP_API_KEY_ENV=AGENTIDP_GROK_API_KEY ACP_MCP=config \
    ACP_CONFIG_TEMPLATE=/etc/agentidp/grok-config.toml.tmpl ACP_CONFIG_PATH=~/.grok/config.toml \
    GROK_DISABLE_AUTOUPDATER=1
