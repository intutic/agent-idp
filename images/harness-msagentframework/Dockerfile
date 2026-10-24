# harness-msagentframework: the Microsoft Agent Framework catalog harness. Build context is images/:
#   docker build -f images/harness-msagentframework/Dockerfile \
#     --build-arg AGENT_FRAMEWORK_VERSION=... --build-arg AGENT_FRAMEWORK_OPENAI_VERSION=... images
# The OpenAI provider is its own package (agent-framework-openai) on its own version line.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG AGENT_FRAMEWORK_VERSION
ARG AGENT_FRAMEWORK_OPENAI_VERSION
RUN pip install --no-cache-dir "agent-framework-core==${AGENT_FRAMEWORK_VERSION}" \
      "agent-framework-openai==${AGENT_FRAMEWORK_OPENAI_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-msagentframework/main.py /app/main.py
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
