# harness-copilot: GitHub Copilot CLI (@github/copilot), an Agent Client Protocol agent
# (`copilot --acp`) on the platform's model through its bring-your-own-key provider, on the ACP
# family's base image. Build context is images/:
#   docker build -f images/harness-copilot/Dockerfile --build-arg COPILOT_CLI_VERSION=1.0.103 images
# The CLI is proprietary (GitHub's terms): this project never publishes the built image. Build it
# yourself and push it to your own registry (docs/guides/byo-harness.md, "Claude Code" shows how).
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG COPILOT_CLI_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@github/copilot@${COPILOT_CLI_VERSION}" && npm cache clean --force
USER 65532:65532
# Copilot's bring-your-own-key provider is the platform's model: its base URL, key (the platform's
# placeholder: the guardian holds the real one) and model from the adapter's env. Offline: no
# GitHub sign-in, telemetry, web tools, GitHub MCP server or auto-update (the sandbox has no route
# out). Every tool, path and URL is allowed (the sandbox contains the agent).
ENV ACP_COMMAND="copilot --acp --allow-all --no-auto-update --disable-client-telemetry" \
    ACP_BASE_URL_ENV=COPILOT_PROVIDER_BASE_URL ACP_API_KEY_ENV=COPILOT_PROVIDER_API_KEY ACP_MODEL_ENV=COPILOT_MODEL \
    ACP_SYSTEM_FILE=AGENTS.md ACP_HARNESS_NAME=harness-copilot \
    COPILOT_PROVIDER_TYPE=openai COPILOT_OFFLINE=true COPILOT_AUTO_UPDATE=false
