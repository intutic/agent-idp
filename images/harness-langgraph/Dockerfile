# harness-langgraph: the LangGraph catalog harness. Build context is images/:
#   docker build -f images/harness-langgraph/Dockerfile --build-arg LANGGRAPH_VERSION=... images
# Versions are pinned from hack/versions.env by the caller (bootstrap, CI, make images).
FROM python:3.12-slim
ARG LANGGRAPH_VERSION
ARG LANGCHAIN_OPENAI_VERSION
RUN pip install --no-cache-dir "langgraph==${LANGGRAPH_VERSION}" "langchain-openai==${LANGCHAIN_OPENAI_VERSION}"
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-langgraph/main.py /app/main.py
RUN useradd --uid 65532 --no-create-home harness
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app
ENTRYPOINT ["python3", "/app/main.py"]
