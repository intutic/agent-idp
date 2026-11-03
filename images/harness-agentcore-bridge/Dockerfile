# harness-agentcore-bridge: arc-agentcore (sdk/go/arc/cmd/arc-agentcore), the bridge a class whose
# image speaks the AWS Bedrock AgentCore Runtime contract runs beside it (HarnessClass spec.bridge):
# it serves the Agent Runtime Contract on ARC_PORT and calls the image's /invocations on
# localhost. Build context is the repository root.
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace/sdk/go/arc
COPY sdk/go/arc/go.mod sdk/go/arc/go.sum ./
# Retry: proxy.golang.org drops a request now and then, and the harness matrix builds this around a hundred times a run.
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && exit 1; sleep $((i * 5)); done
COPY sdk/go/arc/ ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -o /arc-agentcore ./cmd/arc-agentcore
RUN mkdir -p /out/workspace

FROM scratch
COPY --from=builder /arc-agentcore /arc-agentcore
# The workspace it keeps its tasks in (contract 0.3, §3a), owned by its user.
COPY --from=builder --chown=65532:65532 /out/workspace /workspace
USER 65532:65532
ENTRYPOINT ["/arc-agentcore"]
