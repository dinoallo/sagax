#!/usr/bin/env bash
set -euo pipefail
export GOCACHE="${GOCACHE:-/tmp/go-build}"
export GOPATH="${GOPATH:-/tmp/gopath}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE=${IMAGE:-registry.dev-1.internal:5000/sagax/agent:dev}
CGO_ENABLED=0 GOFLAGS="-mod=mod -buildvcs=false" go build -o "$ROOT/bin/sagax-agent" "$ROOT/cmd/sagax-agent"
docker build -f "$ROOT/deploy/docker/agent.Dockerfile" -t "$IMAGE" "$ROOT"
docker push "$IMAGE"
echo "pushed $IMAGE"
