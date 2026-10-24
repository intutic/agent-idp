# harness-codex: OpenAI's Codex CLI (Apache-2.0) as the Codex catalog harness. Build context is images/:
#   docker build -f images/harness-codex/Dockerfile --build-arg CODEX_VERSION=0.164.0 images
# Node for the CLI, Python for arc-shim and its Codex app-server family adapter (arc_codex).
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:22-bookworm-slim
ARG CODEX_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends python3 git ca-certificates && rm -rf /var/lib/apt/lists/* \
 && npm install -g "@openai/codex@${CODEX_VERSION}" && npm cache clean --force
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_stdio.py arc-shim/arc_codex.py /app/
COPY harness-codex/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
