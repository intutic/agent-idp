# harbor-runner: Harbor (harbor-framework/harbor) with the platform's environment plug-in, to run
# evaluations in an Agent-IDP SandboxService of the Native flavor (docs/guides/harbor.md).
# Build context is the repository root:
#   docker build -f images/harbor-runner/Dockerfile --build-arg HARBOR_VERSION=<pin> .
FROM python:3.12-slim-bookworm
ARG HARBOR_VERSION
RUN test -n "${HARBOR_VERSION}" && pip install --no-cache-dir "harbor==${HARBOR_VERSION}"
COPY sdk/python/agentidp-harbor /src/agentidp-harbor
RUN pip install --no-cache-dir --no-deps /src/agentidp-harbor && rm -rf /src
COPY images/harbor-runner/run.py /opt/agentidp-harbor/run.py
COPY images/harbor-runner/tasks /opt/agentidp-harbor/tasks
# A compose task (a built main beside a service): runs only in a Docker sandbox (native.docker).
COPY images/harbor-runner/compose-tasks /opt/agentidp-harbor/compose-tasks
RUN useradd --uid 65532 --create-home harbor && mkdir -p /work && chown 65532:65532 /work
USER 65532:65532
WORKDIR /work
ENV PYTHONUNBUFFERED=1 HOME=/home/harbor
ENTRYPOINT ["python3", "/opt/agentidp-harbor/run.py"]
