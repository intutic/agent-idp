#!/usr/bin/env bash
# Regenerates pkg/kagent/instancepb (kagent 1.0's AgentInstanceService gRPC client) from the
# vendored, validate-stripped protos under third_party/proto/kagent/api/v1alpha1. Imports the
# same module the rest of the repo builds with (google.golang.org/protobuf, google.golang.org/grpc).
# Needs protoc and bin/protoc-gen-go + bin/protoc-gen-go-grpc (go install from the versions in go.mod).
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"
PATH="${ROOT_DIR}/bin:${PATH}" protoc \
  -I third_party/proto \
  --go_out=pkg/kagent/instancepb --go_opt=paths=source_relative \
  --go_opt='Mkagent/api/v1alpha1/common.proto=github.com/intutic/agent-idp/pkg/kagent/instancepb;instancepb' \
  --go_opt='Mkagent/api/v1alpha1/agent_instances.proto=github.com/intutic/agent-idp/pkg/kagent/instancepb;instancepb' \
  --go-grpc_out=pkg/kagent/instancepb --go-grpc_opt=paths=source_relative \
  --go-grpc_opt='Mkagent/api/v1alpha1/common.proto=github.com/intutic/agent-idp/pkg/kagent/instancepb;instancepb' \
  --go-grpc_opt='Mkagent/api/v1alpha1/agent_instances.proto=github.com/intutic/agent-idp/pkg/kagent/instancepb;instancepb' \
  kagent/api/v1alpha1/common.proto kagent/api/v1alpha1/agent_instances.proto
# paths=source_relative nests the output under kagent/api/v1alpha1/; flatten into the package dir.
mv pkg/kagent/instancepb/kagent/api/v1alpha1/*.pb.go pkg/kagent/instancepb/
rm -rf pkg/kagent/instancepb/kagent
gofmt -w pkg/kagent/instancepb/*.pb.go
ls pkg/kagent/instancepb
