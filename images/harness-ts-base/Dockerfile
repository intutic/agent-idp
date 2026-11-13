# harness-ts-base: the base image of the TypeScript catalog harnesses: Node 24 and the TypeScript
# ARC SDK (@intutic/arc, sdk/ts/arc), compiled and installed in /app, where each harness image
# adds its framework and its main.ts (Node runs it as TypeScript). Build context is the repo root:
#   docker build -f images/harness-ts-base/Dockerfile .
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:24-bookworm-slim AS sdk
WORKDIR /src
COPY sdk/ts/arc/package.json sdk/ts/arc/package-lock.json sdk/ts/arc/tsconfig.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund
COPY sdk/ts/arc/src ./src
RUN npm run build && npm pack --silent && mv intutic-arc-*.tgz /intutic-arc.tgz

FROM node:24-bookworm-slim AS node
# Node without npm, corepack or yarn (node:24-bookworm-slim is this Debian plus those): nothing
# runs them at run time, and npm's own dependencies are outside the CNCF licence allowlist. A build
# step that needs npm bind-mounts it from the node image, so no layer carries it; the npm and npx
# links below resolve only during such a step.
FROM debian:bookworm-slim
COPY --from=node /usr/local/bin/node /usr/local/bin/node
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
COPY --from=sdk /intutic-arc.tgz /opt/intutic-arc.tgz
WORKDIR /app
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    printf '{"name":"agentidp-harness","private":true,"type":"module"}\n' > package.json \
    && npm install --omit=dev --no-audit --no-fund /opt/intutic-arc.tgz && npm cache clean --force
# The workspace the SDK keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN mkdir -p /workspace /home/harness && chown 65532:65532 /workspace /home/harness
ENV NODE_ENV=production HOME=/home/harness
EXPOSE 8080
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
USER 65532:65532
