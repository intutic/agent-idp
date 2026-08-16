# harness-echo: reference BYO harness implementing the Agent-IDP AGENTIDP_* env contract
# and kagent's BYO A2A protocol surface (see main.go's doc comment for the verified shape).
FROM golang:1.26 AS builder
WORKDIR /workspace
COPY go.mod go.mod
COPY main.go main.go
RUN CGO_ENABLED=0 go build -a -o harness-echo main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/harness-echo .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/harness-echo"]
