# harness-hermes: Hermes Agent (NousResearch/hermes-agent, MIT), an Agent Client Protocol agent
# (`hermes-acp`) on an OpenAI-compatible model, on arc-shim's ACP adapter (images/arc-shim/arc_acp.py).
# Hermes's dependencies are pinned for Python 3.14 and resolve only through its lockfile, so it is
# installed with uv from its tag, not from the ACP family's Node base. Build context is images/:
#   docker build -f images/harness-hermes/Dockerfile --build-arg HERMES_AGENT_REF=v0.22.5 --build-arg UV_VERSION=0.11.6 images
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.14-slim
ARG HERMES_AGENT_REF
ARG UV_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir "uv==${UV_VERSION}" \
 && git clone --depth 1 --branch "${HERMES_AGENT_REF}" https://github.com/NousResearch/hermes-agent.git /opt/hermes \
 && cd /opt/hermes && UV_PROJECT_ENVIRONMENT=/opt/hermes/.venv uv sync --frozen --no-dev --no-cache --extra acp --extra mcp \
 && rm -rf /opt/hermes/.git && pip uninstall -y uv
WORKDIR /app
COPY arc-shim/arc_shim.py arc-shim/arc_stdio.py arc-shim/arc_acp.py /app/
COPY harness-acp-base/main.py /app/main.py
# Hermes's config, rendered per conversation: the platform's model as a custom OpenAI-compatible
# provider, the bound tools as its MCP server (ACP_MCP=config: a stable name for an SOP to name),
# every tool offered up front (no tool search), no telemetry, update checks or borrowed
# logins (the sandbox has no route out).
COPY harness-hermes/config.yaml.tmpl /etc/agentidp/hermes-config.yaml.tmpl
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown -R 65532:65532 /workspace /home/harness
VOLUME ["/workspace"]
EXPOSE 8080
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness PATH=/opt/hermes/.venv/bin:$PATH \
    ACP_COMMAND="hermes-acp" ACP_SYSTEM_FILE=AGENTS.md ACP_HARNESS_NAME=harness-hermes \
    ACP_CONFIG_TEMPLATE=/etc/agentidp/hermes-config.yaml.tmpl ACP_CONFIG_PATH=~/.hermes/config.yaml \
    ACP_MCP=config
USER 65532:65532
ENTRYPOINT ["python3", "/app/main.py"]
