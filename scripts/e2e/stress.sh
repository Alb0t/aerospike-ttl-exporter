#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
source scripts/docker-go.sh
runner="ttl-load-$$"
db="ttl-load-db-$$"
cleanup() {
  docker unpause "$db" >/dev/null 2>&1 || true
  docker rm -f "$db" >/dev/null 2>&1 || true
  docker rm -f "$runner" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker_go -d --name "$runner" -- sleep infinity >/dev/null
docker run -d --name "$db" --network "container:$runner" \
  -v "$PWD/scripts/e2e/aerospike.conf:/etc/aerospike/aerospike.template.conf:ro" \
  aerospike/aerospike-server-enterprise:latest >/dev/null
# Use a release build for process memory measurements.
docker exec "$runner" go build -o /tmp/exporter .
docker exec -e TTL_STRESS=1 "$runner" go test -tags=e2e -run '^TestLoad$' -count=1 -timeout=6m -v ./scripts/e2e
docker exec "$runner" go build -race -tags=e2e -o /tmp/exporter .
# Stall in-flight metadata requests, leaving the exporter and HTTP server live.
(
  docker exec "$runner" sh -c 'until test -f /tmp/stall; do sleep 0.05; done'
  docker pause "$db" >/dev/null
  docker exec "$runner" rm /tmp/pause-pressure.paused
  docker exec "$runner" sh -c 'until test -f /tmp/resume; do sleep 0.05; done'
  docker unpause "$db" >/dev/null
) &
stall=$!
docker exec -e TTL_E2E_DISPOSABLE=1 -e TTL_STRESS=1 "$runner" go test -tags=e2e -run '^TestPressure$' -count=1 -timeout=90s -v ./scripts/e2e
wait "$stall"
