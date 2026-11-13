# harness-aisdkharness: the AI SDK Harness catalog harness on the TypeScript ARC SDK
# (harness-ts-base): a HarnessAgent over the AI SDK's ACP adapter, driving OpenCode, installed
# here. The bridge's own packages are installed now (`main.ts --prepare`, with pnpm, which is
# removed after), so a sandbox installs nothing at run time. Build context is images/; versions
# are pinned from hack/versions.env by the caller.
ARG TS_BASE_IMAGE=ghcr.io/intutic/harness-ts-base:dev
FROM ${TS_BASE_IMAGE}
ARG AI_SDK_VERSION
ARG AI_SDK_OPENAI_COMPATIBLE_VERSION
ARG ZOD_VERSION
ARG AI_SDK_HARNESS_VERSION
ARG AI_SDK_HARNESS_ACP_VERSION
ARG OPENCODE_VERSION
ARG PNPM_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install --omit=dev --no-audit --no-fund "ai@${AI_SDK_VERSION}" "@ai-sdk/openai-compatible@${AI_SDK_OPENAI_COMPATIBLE_VERSION}" \
      "zod@${ZOD_VERSION}" "@ai-sdk/harness@${AI_SDK_HARNESS_VERSION}" "@ai-sdk/harness-acp@${AI_SDK_HARNESS_ACP_VERSION}" \
    && npm install -g --no-audit --no-fund "opencode-ai@${OPENCODE_VERSION}" && npm cache clean --force
COPY harness-aisdkharness/main.ts harness-aisdkharness/local-sandbox.ts /app/
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g --no-audit --no-fund "pnpm@${PNPM_VERSION}"
USER 65532:65532
RUN node /app/main.ts --prepare
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm uninstall -g pnpm && npm cache clean --force && rm -rf /home/harness/.cache /home/harness/.local/share/pnpm
USER 65532:65532
ENTRYPOINT ["node", "/app/main.ts"]
