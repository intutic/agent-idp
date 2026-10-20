# harness-sweagent: the SWE-Agent catalog harness. Build context is images/:
#   docker build -f images/harness-sweagent/Dockerfile --build-arg SWE_AGENT_REF=v1.1.0 --build-arg LITELLM_PY_VERSION=... images
# SWE-agent is installed from its git tag as the project documents (the PyPI name is taken by
# an unrelated package): the checkout keeps config/ and tools/, which sweagent resolves relative
# to the package at import time. SWE-ReX's local deployment runs the tools in this container.
# litellm is pinned with it: SWE-agent accepts any release, and litellm 1.106.0 (resolved on
# 2026-10-20) fails every completion with "No module named 'mcp'", which SWE-agent retries for
# minutes on end, so the harness never answered a turn.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG SWE_AGENT_REF
ARG LITELLM_PY_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/* \
 && git clone --depth 1 --branch "${SWE_AGENT_REF}" https://github.com/SWE-agent/SWE-agent.git /opt/swe-agent \
 && pip install --no-cache-dir -e /opt/swe-agent "litellm==${LITELLM_PY_VERSION}" && rm -rf /opt/swe-agent/.git \
 # The default tool bundles `pip install` these at run start (tools/*/install.sh); a sandbox has
 # no route to an index, so they are installed here and pip is told never to look one up.
 && pip install --no-cache-dir "tree-sitter==0.21.3" tree-sitter-languages flake8
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-sweagent/main.py harness-sweagent/agentidp_tool.py /app/
# SWE-agent stages its tool bundles, state and the submission patch under /root (hard-wired in
# sweagent/tools/tools.py and agents.py), so the unprivileged harness user owns /root and calls it
# home; sweagent also asserts SWE_AGENT_TRAJECTORY_DIR exists at import time.
RUN useradd --uid 65532 --no-create-home --home-dir /root harness && mkdir -p /workspace /root/trajectories /root/tools \
 && chown -R 65532:65532 /workspace /root /opt/swe-agent
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/root LITELLM_LOCAL_MODEL_COST_MAP=True \
    SWE_AGENT_TRAJECTORY_DIR=/root/trajectories PIP_NO_INDEX=1 PIP_DISABLE_PIP_VERSION_CHECK=1
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
