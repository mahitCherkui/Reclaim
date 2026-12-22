#!/usr/bin/env bash
# Builds the protobuf plugins for the dev container's platform.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p bin/protoc
export GOOS=linux CGO_ENABLED=0 GOARCH
GOARCH=$(docker version --format '{{.Server.Arch}}')
for tool in google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12 google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2; do
  go install "$tool"
  name=$(basename "${tool%@*}")
  # go install puts cross-compiled binaries in a platform subdirectory.
  src="$(go env GOPATH)/bin/${GOOS}_${GOARCH}/$name"
  [ -x "$src" ] || src="$(go env GOPATH)/bin/$name"
  cp "$src" "bin/protoc/$name"
done
