# harness-openwebui: Open WebUI (open-webui, its own licence: its branding stays as it is) on
# arc-shim, its chat pipeline driven by images/harness-openwebui/main.py. torch comes from its
# CPU-only index (a sandbox has no GPU), then Open WebUI from PyPI. A large image: the nightly lane
# runs it, and CI checks it. Build context is images/.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.11-slim
ARG TORCH_VERSION
ARG OPEN_WEBUI_VERSION
RUN pip install --no-cache-dir "torch==${TORCH_VERSION}" --index-url https://download.pytorch.org/whl/cpu \
    && pip install --no-cache-dir "open-webui==${OPEN_WEBUI_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-openwebui/main.py /app/main.py
# The workspace (Open WebUI's state is kept there), owned by the harness's user.
RUN useradd --uid 65532 --create-home --home-dir /home/harness harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
