# harness-acp: an Agent Client Protocol agent as a catalog harness; the image carries Qwen Code
# (Apache-2.0), an ACP agent on an OpenAI-compatible model. Build context is images/:
#   docker build -f images/harness-acp/Dockerfile --build-arg QWEN_CODE_VERSION=0.26.0 images
# Node for the CLI, Python for arc-shim and its ACP family adapter (arc_acp).
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:22-bookworm-slim
ARG QWEN_CODE_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends python3 git ca-certificates && rm -rf /var/lib/apt/lists/* \
 && npm install -g "@qwen-code/qwen-code@${QWEN_CODE_VERSION}" && npm cache clean --force
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_stdio.py arc-shim/arc_acp.py /app/
COPY harness-acp/main.py /app/main.py
# Qwen Code's settings: every tool offered to the model up front (tool search would hide the
# bound MCP tools behind a discovery step), OpenAI-compatible auth, no telemetry (the sandbox has
# no route out).
COPY harness-acp/qwen-settings.json /home/harness/.qwen/settings.json
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown -R 65532:65532 /workspace /home/harness
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
# Qwen Code's ACP mode on the platform's OpenAI-compatible model; its standing instructions file.
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness \
    ACP_COMMAND="qwen --acp --auth-type openai" ACP_SYSTEM_FILE=QWEN.md ACP_HARNESS_NAME=harness-qwen-code \
    QWEN_TELEMETRY_ENABLED=false
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
