# harness-eve: Vercel's eve on the TypeScript ARC SDK (harness-ts-base): the eve app in app/,
# built here and served by `eve start` on localhost, driven by main.ts over eve's session API.
# Build context is images/; versions are pinned from hack/versions.env by the caller.
ARG TS_BASE_IMAGE=ghcr.io/intutic/harness-ts-base:dev
FROM ${TS_BASE_IMAGE}
ARG EVE_VERSION
ARG AI_SDK_VERSION
ARG AI_SDK_OPENAI_COMPATIBLE_VERSION
ARG ZOD_VERSION
USER root
COPY harness-eve/app /app/eve
WORKDIR /app/eve
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install --omit=dev --no-audit --no-fund /opt/intutic-arc.tgz "eve@${EVE_VERSION}" "ai@${AI_SDK_VERSION}" \
      "@ai-sdk/openai-compatible@${AI_SDK_OPENAI_COMPATIBLE_VERSION}" "zod@${ZOD_VERSION}" \
    && npx eve build --skip-sandbox-prewarm && npm cache clean --force \
    && mkdir -p .eve && chown -R 65532:65532 .eve
COPY harness-eve/main.ts /app/eve/harness.ts
USER 65532:65532
ENV ARC_EVE_APP=/app/eve
ENTRYPOINT ["node", "/app/eve/harness.ts"]
