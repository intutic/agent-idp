# harness-anthropicmanaged: the Anthropic Managed Agents catalog harness. Build context is images/:
#   docker build -f images/harness-anthropicmanaged/Dockerfile --build-arg ANTHROPIC_PY_VERSION=... images
# Versions are pinned from hack/versions.env by the caller (bootstrap, CI, make images).
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG ANTHROPIC_PY_VERSION
RUN pip install --no-cache-dir "anthropic==${ANTHROPIC_PY_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-anthropicmanaged/main.py /app/main.py
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN useradd --uid 65532 --no-create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
