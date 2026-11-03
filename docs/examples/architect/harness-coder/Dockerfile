# harness-coder: the ClaudeCode harness plus ssh, for an agent that pushes a branch to a private repo.
# Build context is images/ (like the catalog harnesses: it copies arc-shim and harness-claudecode); this folder is
# passed as the named context "coder":
#   docker buildx build --platform linux/amd64 -f docs/examples/architect/harness-coder/Dockerfile \
#     --build-context coder=docs/examples/architect/harness-coder \
#     --build-arg BRIDGE_IMAGE=<registry>/arc-kagent-bridge:<tag> --build-arg CLAUDE_CODE_VERSION=<version> \
#     -t <registry>/harness-coder:<tag> --push images
# The Claude Code CLI is proprietary (Anthropic's Commercial Terms of Service): build this into YOUR OWN private
# registry and never publish it, as with images/harness-claudecode. See README.md here.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends python3 git ca-certificates openssh-client && rm -rf /var/lib/apt/lists/* \
 && npm install -g "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" && npm cache clean --force
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_claude.py /app/
COPY harness-claudecode/main.py /app/main.py
COPY --from=coder ssh-proxy.py entrypoint.sh /app/
RUN chmod 755 /app/entrypoint.sh && useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["/app/entrypoint.sh"]
