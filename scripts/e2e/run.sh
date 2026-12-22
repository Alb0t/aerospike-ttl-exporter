#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
source scripts/docker-go.sh
runner="ttl-e2e-$$"
db="ttl-db-$$"
cleanup() {
  if [[ $? != 0 ]]; then
    docker logs --tail 30 "$db" 2>&1 || true
  fi
  docker rm -f "$db" >/dev/null 2>&1 || true
  docker rm -f "$runner" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# Keep localhost stable across database replacement. Only the host controls Docker.
docker_go -d --name "$runner" -- sleep infinity >/dev/null
start_db() {
  docker run -d --name "$db" --network "container:$runner" \
    -v "$PWD/scripts/e2e/aerospike.conf:/etc/aerospike/aerospike.template.conf:ro" \
    aerospike/aerospike-server-enterprise:latest >/dev/null
}
start_db
docker exec "$runner" go build -race -tags=e2e -o /tmp/exporter .
# A cold restart discards in-memory set metadata, unlike deleting the last key.
(
  docker exec "$runner" sh -c 'until test -e /tmp/restart; do sleep 0.2; done'
  docker rm -f "$db" >/dev/null
  docker exec "$runner" sh -c 'touch /tmp/offline; until test -e /tmp/reconnect; do sleep 0.2; done'
  start_db
) &
restart=$!
docker exec -e TTL_E2E_DISPOSABLE=1 "$runner" go test -tags=e2e -count=1 -timeout=3m -v ./scripts/e2e
wait "$restart"
