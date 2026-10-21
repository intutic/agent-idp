#!/usr/bin/env bash
# Regenerates pkg/kagent/sessionpb (kagent 1.0's SessionService gRPC client) from the vendored,
# validate-stripped protos under third_party/proto/kagent/api/v1 (hack/strip-protovalidate.py makes
# them from kagent's own). Imports the same module the rest of the repo builds with
# (google.golang.org/protobuf, google.golang.org/grpc).
# Needs protoc and bin/protoc-gen-go + bin/protoc-gen-go-grpc (go install from the versions in go.mod).
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"
PKG=github.com/intutic/agent-idp/pkg/kagent/sessionpb
FILES=(kagent/api/v1/common.proto kagent/api/v1/runtime.proto kagent/api/v1/sessions.proto)
maps=()
for f in "${FILES[@]}"; do
  maps+=(--go_opt="M${f}=${PKG};sessionpb" --go-grpc_opt="M${f}=${PKG};sessionpb")
done
mkdir -p pkg/kagent/sessionpb
PATH="${ROOT_DIR}/bin:${PATH}" protoc \
  -I third_party/proto \
  --go_out=pkg/kagent/sessionpb --go_opt=paths=source_relative \
  --go-grpc_out=pkg/kagent/sessionpb --go-grpc_opt=paths=source_relative \
  "${maps[@]}" "${FILES[@]}"
# paths=source_relative nests the output under kagent/api/v1/; flatten into the package dir.
mv pkg/kagent/sessionpb/kagent/api/v1/*.pb.go pkg/kagent/sessionpb/
rm -rf pkg/kagent/sessionpb/kagent
gofmt -w pkg/kagent/sessionpb/*.pb.go
ls pkg/kagent/sessionpb
