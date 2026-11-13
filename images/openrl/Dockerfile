# OpenRL (github.com/openrl-dev/openrl) in CPU single-process mode, for ModelBuilds of method
# openrl (charts/agent-idp/templates/argo-integration/workflow-template-openrl.yaml). Upstream
# publishes only a CUDA server image. Built from the tag in hack/versions.env (OPENRL_VERSION):
#   docker build --build-arg OPENRL_VERSION=v0.0.9 --target server -t .../openrl-server images/openrl
#   docker build --build-arg OPENRL_VERSION=v0.0.9 --target tiny-loop -t .../openrl-tiny-loop images/openrl
# The tiny-loop target is upstream's two-step tiny RL example, M55's loop.
ARG OPENRL_VERSION
FROM alpine/git:2.49.1 AS source
ARG OPENRL_VERSION
RUN git clone --depth 1 --branch "${OPENRL_VERSION}" https://github.com/openrl-dev/openrl.git /src

FROM python:3.12-slim AS server
COPY --from=ghcr.io/astral-sh/uv:0.9.7 /uv /usr/local/bin/uv
WORKDIR /app
COPY --from=source /src/pyproject.toml /src/uv.lock ./
COPY --from=source /src/src ./src
RUN uv sync --frozen --extra cpu --no-dev
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1 HOME=/tmp
# Loopback only: OpenRL authenticates nobody and saves to any path a client names.
CMD ["python", "-m", "uvicorn", "server.api_server:app", "--host", "127.0.0.1", "--port", "8000"]

# server-gpu: the same server on one NVIDIA GPU (upstream's gpu extra: CUDA 12.9 torch wheels, which
# bring their own CUDA libraries; the node provides the driver). Single-process mode samples with
# torch, so no vLLM. Still bound to loopback: OpenRL has no authentication. linux/amd64 only.
FROM python:3.12-slim AS server-gpu
# Triton compiles GPU kernels at run time and needs a C compiler (found live on an L4, 2026-11-12).
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && rm -rf /var/lib/apt/lists/*
COPY --from=ghcr.io/astral-sh/uv:0.9.7 /uv /usr/local/bin/uv
WORKDIR /app
COPY --from=source /src/pyproject.toml /src/uv.lock ./
COPY --from=source /src/src ./src
RUN uv sync --frozen --extra gpu --no-dev
# The node provides the driver: GKE mounts its libraries at /usr/local/nvidia, and the NVIDIA
# container toolkit (the GPU Operator) injects them when asked for these capabilities.
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1 HOME=/tmp \
    LD_LIBRARY_PATH=/usr/local/nvidia/lib64:/usr/local/nvidia/lib \
    NVIDIA_VISIBLE_DEVICES=all NVIDIA_DRIVER_CAPABILITIES=compute,utility
CMD ["python", "-m", "uvicorn", "server.api_server:app", "--host", "127.0.0.1", "--port", "8000"]

FROM python:3.12-slim AS tiny-loop
COPY --from=ghcr.io/astral-sh/uv:0.9.7 /uv /usr/local/bin/uv
WORKDIR /app
COPY --from=source /src/examples ./examples
RUN uv sync --project examples --frozen --no-dev
ENV PATH=/app/examples/.venv/bin:$PATH PYTHONUNBUFFERED=1 HF_HOME=/tmp/hf
CMD ["python", "examples/tiny/tiny_rl.py"]
