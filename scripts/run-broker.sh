#!/usr/bin/env bash
# Build and run the sagaxd broker in Docker with host networking.
set -euo pipefail
export GOCACHE="${GOCACHE:-/tmp/go-build}"
export GOPATH="${GOPATH:-/tmp/gopath}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE=${IMAGE:-sagax-broker:dev}
CONTAINER=${CONTAINER:-sagax-broker}
BROKER_IP=${BROKER_IP:-192.168.128.103}
BROKER_DNS=${BROKER_DNS:-broker.sagax.local}
CERT_DIR=${CERT_DIR:-$ROOT/deploy/certs/out}
RUNTIME_DIR=${RUNTIME_DIR:-$ROOT/deploy/runtime}
STALE_AFTER=${STALE_AFTER:-60s}
OFFLINE_AFTER=${OFFLINE_AFTER:-300s}
SSH_TARGET_RETENTION=${SSH_TARGET_RETENTION:-24h}
# Optional SSH user-certificate signing. Set SSH_ENABLED=true and provide
# ssh_user_ca in CERT_DIR plus ssh-policy.json in RUNTIME_DIR.
SSH_ENABLED=${SSH_ENABLED:-false}
SSH_POLICY_FILE=${SSH_POLICY_FILE:-$RUNTIME_DIR/ssh-policy.json}

if [[ ! -f "$CERT_DIR/broker.crt" ]]; then
  BROKER_IP="$BROKER_IP" BROKER_DNS="$BROKER_DNS" "$ROOT/deploy/certs/gen-certs.sh" "$CERT_DIR"
fi

CGO_ENABLED=0 GOFLAGS="-mod=mod -buildvcs=false" go build -o "$ROOT/bin/sagaxd" "$ROOT/cmd/sagaxd"
docker build -f "$ROOT/deploy/docker/broker.Dockerfile" -t "$IMAGE" "$ROOT"
mkdir -p "$RUNTIME_DIR"
docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
SSH_ARGS=()
if [[ "$SSH_ENABLED" == "true" ]]; then
  SSH_ARGS+=(--ssh --ssh-user-ca-key /certs/ssh_user_ca --ssh-policy-file "/state/$(basename "$SSH_POLICY_FILE")")
fi
docker run -d --name "$CONTAINER" --network host \
  -v "$CERT_DIR:/certs:ro" \
  -v "$RUNTIME_DIR:/state" \
  "$IMAGE" \
  --listen "$BROKER_IP:8443" \
  --ca /certs/ca.crt \
  --cert /certs/broker.crt \
  --key /certs/broker.key \
  --state-file /state/state.json \
  --stale-after "$STALE_AFTER" \
  --offline-after "$OFFLINE_AFTER" \
  --ssh-target-retention "$SSH_TARGET_RETENTION" \
  ${SSH_ARGS[@]+"${SSH_ARGS[@]}"}

sleep 1
docker ps --filter "name=$CONTAINER" --format '{{.Status}} {{.Names}}'
docker logs "$CONTAINER" 2>&1 | tail -5
