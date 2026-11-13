# harness-acp-base: the Agent Client Protocol family's base image. arc-shim and its ACP adapter
# (arc_acp), Node for the agents (most ACP agents are npm packages) and Python for the shim, the
# harness user, and arc-kagent-bridge. An ACP agent's image is FROM this one: it installs the
# agent and sets ACP_COMMAND and the other ACP_* variables (images/arc-shim/arc_acp.py), and needs
# no adapter of its own. Build context is images/:
#   docker build -f images/harness-acp-base/Dockerfile images
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
# Node 24 (LTS): OpenClaw needs 24.22.1 or later.
FROM node:24-bookworm-slim AS node
# Node without npm, corepack or yarn (node:24-bookworm-slim is this Debian plus those): nothing
# runs them at run time, and npm's own dependencies are outside the CNCF licence allowlist. A build
# step that needs npm bind-mounts it from the node image, so no layer carries it; the npm and npx
# links below resolve only during such a step.
FROM debian:bookworm-slim
COPY --from=node /usr/local/bin/node /usr/local/bin/node
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
RUN apt-get update && apt-get install -y --no-install-recommends python3 git ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_stdio.py arc-shim/arc_acp.py /app/
COPY harness-acp-base/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown -R 65532:65532 /workspace /home/harness
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
USER 65532:65532
ENTRYPOINT ["python3", "/app/main.py"]
