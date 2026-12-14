#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT

GOWORK=off go -C "$workspace" work init "$PWD" "$PWD/grpc" "$PWD/hash" "$PWD/examples"
GOWORK="$workspace/go.work" go test -shuffle=on ./grpc/... ./hash/... ./examples/...
