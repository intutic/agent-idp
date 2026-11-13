# harness-gemini: Gemini CLI (@google/gemini-cli, Apache-2.0), an Agent Client Protocol agent
# (`gemini --acp`) on the Gemini API, on the ACP family's base image. The platform's model answers
# that API: LiteLLM serves generateContent for any model, behind the guardian. Build context is
# images/:
#   docker build -f images/harness-gemini/Dockerfile --build-arg GEMINI_CLI_VERSION=0.65.0 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG GEMINI_CLI_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@google/gemini-cli@${GEMINI_CLI_VERSION}" && npm cache clean --force
# Gemini CLI's settings, rendered per conversation: API-key auth (the key is the platform's
# placeholder: the guardian holds the real one), the agent's model, no folder trust (an untrusted
# folder turns its MCP servers off; the sandbox is the boundary), no update checks, usage
# statistics or telemetry (the sandbox has no route out).
COPY harness-gemini/settings.json.tmpl /etc/agentidp/gemini-settings.json.tmpl
USER 65532:65532
ENV ACP_COMMAND="gemini --acp --approval-mode yolo" ACP_PROTOCOL=gemini ACP_AUTH_METHOD=gemini-api-key \
    ACP_SYSTEM_FILE=GEMINI.md ACP_HARNESS_NAME=harness-gemini \
    ACP_CONFIG_TEMPLATE=/etc/agentidp/gemini-settings.json.tmpl ACP_CONFIG_PATH=~/.gemini/settings.json
