# harness-crewai: the CrewAI catalog harness. Build context is images/:
#   docker build -f images/harness-crewai/Dockerfile --build-arg CREWAI_VERSION=... images
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM python:3.12-slim
ARG CREWAI_VERSION
RUN pip install --no-cache-dir "crewai==${CREWAI_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-crewai/main.py /app/main.py
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
# CrewAI phones home unless told not to; the sandbox has no route out, so without these it
# waits on telemetry timeouts on every turn.
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness \
    CREWAI_TELEMETRY_OPT_OUT=true CREWAI_DISABLE_TELEMETRY=true OTEL_SDK_DISABLED=true CREWAI_TRACING_ENABLED=false
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
