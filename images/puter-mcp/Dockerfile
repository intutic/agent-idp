# puter-mcp: a Puter user's files as MCP tools (hack/puter, docs/guides/puter.md).
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
# Retry: proxy.golang.org drops a request now and then, and the harness matrix builds this around a hundred times a run.
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && exit 1; sleep $((i * 5)); done
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o puter-mcp .

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/puter-mcp .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/puter-mcp"]
