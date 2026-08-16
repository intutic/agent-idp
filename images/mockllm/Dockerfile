# mockllm: deterministic OpenAI-compatible test server for kind/CI e2e (no vendor keys).
FROM golang:1.26 AS builder
WORKDIR /workspace
COPY go.mod go.mod
COPY main.go main.go
RUN CGO_ENABLED=0 go build -a -o mockllm main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/mockllm .
USER 65532:65532
EXPOSE 8000
ENTRYPOINT ["/mockllm"]
