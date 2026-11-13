# harness-aisdkworkflow: the AI SDK Workflow (WorkflowAgent) catalog harness on the TypeScript ARC SDK (harness-ts-base). Build
# context is images/; versions are pinned from hack/versions.env by the caller (make images, CI).
ARG TS_BASE_IMAGE=ghcr.io/intutic/harness-ts-base:dev
FROM ${TS_BASE_IMAGE}
ARG AI_SDK_VERSION
ARG AI_SDK_OPENAI_COMPATIBLE_VERSION
ARG ZOD_VERSION
ARG AI_SDK_WORKFLOW_VERSION
ARG WORKFLOW_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install --omit=dev --no-audit --no-fund "ai@${AI_SDK_VERSION}" "@ai-sdk/openai-compatible@${AI_SDK_OPENAI_COMPATIBLE_VERSION}" "zod@${ZOD_VERSION}" \
      "@ai-sdk/workflow@${AI_SDK_WORKFLOW_VERSION}" "workflow@${WORKFLOW_VERSION}" && npm cache clean --force
COPY harness-aisdkworkflow/main.ts /app/main.ts
USER 65532:65532
ENTRYPOINT ["node", "/app/main.ts"]
