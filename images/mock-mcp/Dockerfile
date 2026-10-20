# mock-mcp: deterministic MCP (Streamable HTTP) test server for kind/CI e2e (M13).
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o mock-mcp .

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/mock-mcp .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mock-mcp"]
