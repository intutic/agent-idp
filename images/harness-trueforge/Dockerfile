# harness-trueforge: TrueForge (truefoundry/trueforge, MIT) as the TrueForge catalog harness. Build context is images/:
#   docker build -f images/harness-trueforge/Dockerfile --build-arg TRUEFORGE_VERSION=0.180.0 images
# Node for the TrueForge server, Python for arc-shim and its TrueForge adapter (arc_trueforge).
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:22-bookworm-slim AS node
# Node without npm, corepack or yarn (node:22-bookworm-slim is this Debian plus those): nothing
# runs them at run time, and npm's own dependencies are outside the CNCF licence allowlist. A build
# step that needs npm bind-mounts it from the node image, so no layer carries it; the npm and npx
# links below resolve only during such a step.
FROM debian:bookworm-slim
COPY --from=node /usr/local/bin/node /usr/local/bin/node
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
ARG TRUEFORGE_VERSION
RUN --mount=type=bind,from=node:22-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    apt-get update && apt-get install -y --no-install-recommends python3 ca-certificates && rm -rf /var/lib/apt/lists/* \
 && npm install -g "@truefoundry/trueforge@${TRUEFORGE_VERSION}" && npm cache clean --force
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_trueforge.py /app/
COPY harness-trueforge/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
