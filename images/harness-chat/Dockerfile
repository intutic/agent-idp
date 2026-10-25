# harness-chat: the reference multi-turn Python harness, arc-shim plus a one-call adapter
# (see main.py). Build context is images/ so the shared shim can be copied in:
#   docker build -f images/harness-chat/Dockerfile images
# distroless/python3 has no shell or package manager; the shim and adapter are standard
# library only, so nothing needs installing.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
# The workspace the shim keeps its tasks in (contract 0.3, §3a), owned by the harness's user:
# distroless has no shell to make it with.
FROM debian:bookworm-slim AS workspace
RUN mkdir -p /workspace
FROM gcr.io/distroless/python3-debian12:nonroot
COPY --from=workspace --chown=nonroot:nonroot /workspace /workspace
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-chat/main.py /app/main.py
# Numeric, so the sandbox's runAsNonRoot can verify it (distroless's nonroot is 65532).
USER 65532:65532
EXPOSE 8080
# stdout is block-buffered off a TTY; without this no log line reaches `kubectl logs`.
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
