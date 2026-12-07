#!/usr/bin/env bash
set -euo pipefail
CONTAINER=${CONTAINER:-sagax-broker}
docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
echo "stopped $CONTAINER"
