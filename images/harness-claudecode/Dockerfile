# harness-claudecode: Anthropic's Claude Code CLI as the ClaudeCode catalog harness. Build context is images/:
#   docker build -f images/harness-claudecode/Dockerfile --build-arg CLAUDE_CODE_VERSION=... images
# The CLI is proprietary (Anthropic's Commercial Terms of Service): this project never publishes the
# built image. Build it yourself and push it to your own registry (docs/guides/byo-harness.md).
# Node for the CLI, Python for arc-shim.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends python3 git ca-certificates && rm -rf /var/lib/apt/lists/* \
 && npm install -g "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" && npm cache clean --force
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_claude.py /app/
COPY harness-claudecode/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
