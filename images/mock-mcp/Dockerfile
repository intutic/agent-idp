# mock-mcp: deterministic MCP (Streamable HTTP) test server for kind/CI e2e (M13).
FROM golang:1.26 AS builder
WORKDIR /workspace
COPY go.mod go.mod
COPY main.go main.go
RUN CGO_ENABLED=0 go build -a -o mock-mcp main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/mock-mcp .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mock-mcp"]
