# harness-mastra: the Mastra catalog harness on the TypeScript ARC SDK (harness-ts-base). Build
# context is images/; versions are pinned from hack/versions.env by the caller (make images, CI).
ARG TS_BASE_IMAGE=ghcr.io/intutic/harness-ts-base:dev
FROM ${TS_BASE_IMAGE}
ARG MASTRA_CORE_VERSION
ARG MASTRA_AI_SDK_VERSION
ARG MASTRA_AI_SDK_OPENAI_COMPATIBLE_VERSION
ARG ZOD_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install --omit=dev --no-audit --no-fund "@mastra/core@${MASTRA_CORE_VERSION}" "ai@${MASTRA_AI_SDK_VERSION}" \
      "@ai-sdk/openai-compatible@${MASTRA_AI_SDK_OPENAI_COMPATIBLE_VERSION}" "zod@${ZOD_VERSION}" && npm cache clean --force
COPY harness-mastra/main.ts /app/main.ts
USER 65532:65532
# Mastra's telemetry (PostHog) is off: the sandbox has no route out.
ENV MASTRA_TELEMETRY_DISABLED=1
ENTRYPOINT ["node", "/app/main.ts"]
