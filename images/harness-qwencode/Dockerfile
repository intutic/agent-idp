# harness-qwencode: Qwen Code (Apache-2.0), an Agent Client Protocol agent on an OpenAI-compatible
# model, on the ACP family's base image. Build context is images/:
#   docker build -f images/harness-qwencode/Dockerfile --build-arg QWEN_CODE_VERSION=0.26.0 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG QWEN_CODE_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@qwen-code/qwen-code@${QWEN_CODE_VERSION}" && npm cache clean --force
# Qwen Code's settings: every tool offered to the model up front (tool search would hide the
# bound MCP tools behind a discovery step), OpenAI-compatible auth, no telemetry (the sandbox has
# no route out).
COPY --chown=65532:65532 harness-qwencode/qwen-settings.json /home/harness/.qwen/settings.json
USER 65532:65532
# Qwen Code's ACP mode on the platform's OpenAI-compatible model; its standing instructions file.
ENV ACP_COMMAND="qwen --acp --auth-type openai" ACP_SYSTEM_FILE=QWEN.md ACP_HARNESS_NAME=harness-qwen-code \
    QWEN_TELEMETRY_ENABLED=false
