# harness-agentcore: a sample AWS Bedrock AgentCore Runtime image (GET /ping, POST /invocations on
# 8080), the agentcore class's own; the class's bridge (images/harness-agentcore-bridge) serves the
# Agent Runtime Contract beside it. Build context is images/.
FROM python:3.12-slim
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-agentcore/main.py /app/main.py
# The workspace (the bridge keeps its tasks there), owned by the harness's user.
RUN useradd --uid 65532 --no-create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app
ENTRYPOINT ["python3", "/app/main.py"]
