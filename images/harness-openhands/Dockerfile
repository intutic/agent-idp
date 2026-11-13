# harness-openhands: the OpenHands catalog harness. Build context is images/:
#   docker build -f images/harness-openhands/Dockerfile --build-arg OPENHANDS_SDK_VERSION=... --build-arg LITELLM_PY_VERSION=... images
# litellm is pinned too: the SDK accepts any litellm>=1.84.1, and an unpinned resolution is how
# harness-sweagent broke overnight (litellm 1.106.0 needs mcp).
# openhands-sdk + openhands-tools are the agent core the OpenHands application (openhands-ai)
# runs on; the application's own server, UI and browser runtime are not what a harness needs.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG OPENHANDS_SDK_VERSION
ARG LITELLM_PY_VERSION
# lmnr-claude-code-proxy (pulled in by lmnr, the SDK's tracing) is proprietary ("all rights
# reserved"): only lmnr's Claude Agent SDK instrumentation imports it, which OpenHands never loads,
# so it is removed rather than redistributed.
# uv resolves the SDK's OpenTelemetry pins where pip's backtracking gives up (lmnr pins one
# semantic-conventions build; pip tries every opentelemetry-instrumentation release against it).
RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir uv \
 && uv pip install --system --no-cache "openhands-sdk==${OPENHANDS_SDK_VERSION}" "openhands-tools==${OPENHANDS_SDK_VERSION}" "litellm==${LITELLM_PY_VERSION}" \
 && uv pip uninstall --system lmnr-claude-code-proxy \
 && pip uninstall -y uv
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-openhands/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness LITELLM_LOCAL_MODEL_COST_MAP=True
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
