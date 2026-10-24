# harness-googleadk: the Google ADK catalog harness. Build context is images/:
#   docker build -f images/harness-googleadk/Dockerfile --build-arg GOOGLE_ADK_VERSION=... --build-arg LITELLM_PY_VERSION=... images
# ADK reaches an OpenAI-compatible endpoint through its LiteLlm model wrapper, which needs
# the litellm package.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG GOOGLE_ADK_VERSION
ARG LITELLM_PY_VERSION
RUN pip install --no-cache-dir "google-adk==${GOOGLE_ADK_VERSION}" "litellm==${LITELLM_PY_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-googleadk/main.py /app/main.py
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness LITELLM_TELEMETRY=False
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
