# model-onboard: the aidp-model-onboarding pipeline step (see onboard.py). Build:
#   docker build -f images/model-onboard/Dockerfile \
#     --build-arg HUGGINGFACE_HUB_VERSION=... --build-arg BOTO3_VERSION=... --build-arg REQUESTS_VERSION=... \
#     images/model-onboard
FROM python:3.12-slim
ARG HUGGINGFACE_HUB_VERSION
ARG BOTO3_VERSION
ARG REQUESTS_VERSION
RUN pip install --no-cache-dir "huggingface_hub==${HUGGINGFACE_HUB_VERSION}" "boto3==${BOTO3_VERSION}" "requests==${REQUESTS_VERSION}"
WORKDIR /app
COPY onboard.py export_adapter.py /app/
RUN useradd --uid 65532 --create-home onboard
USER 65532:65532
ENV PYTHONUNBUFFERED=1 HF_HOME=/tmp/hf HF_HUB_DISABLE_TELEMETRY=1
ENTRYPOINT ["python3", "/app/onboard.py"]
