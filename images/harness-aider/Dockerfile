# harness-aider: the Aider catalog harness. Build context is images/:
#   docker build -f images/harness-aider/Dockerfile --build-arg AIDER_CHAT_VERSION=... images
# aider-chat requires Python <3.13; git is what Aider expects on PATH even with use_git off.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG AIDER_CHAT_VERSION
RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir "aider-chat==${AIDER_CHAT_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-aider/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness AIDER_ANALYTICS=false AIDER_CHECK_UPDATE=false
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
