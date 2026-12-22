#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
source scripts/docker-go.sh
runner="ttl-parity-$$"
db="ttl-seed-$$"
peer="ttl-peer-$$"
cleanup() {
  if [[ $? != 0 ]]; then
    docker logs --tail 20 "$db" 2>&1 || true
    docker logs --tail 10 "$peer" 2>&1 || true
  fi
  docker rm -f "$db" "$peer" >/dev/null 2>&1 || true
  docker rm -f "$runner" >/dev/null 2>&1 || true
  docker volume rm "$runner" >/dev/null 2>&1 || true
  docker network rm "$runner" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker network create "$runner" >/dev/null
docker volume create "$runner" >/dev/null
docker_go -d --network "$runner" --network-alias seed --name "$runner" -v "$runner:/pki" -- sleep infinity >/dev/null
docker exec "$runner" go build -race -tags=e2e -o /tmp/exporter .
docker exec "$runner" bash scripts/e2e/certs.sh
docker run -d --name "$db" --network "container:$runner" -v "$runner:/pki:ro" \
  -v "$PWD/scripts/e2e/pki.conf:/etc/aerospike/aerospike.template.conf:ro" \
  aerospike/aerospike-server-enterprise:latest >/dev/null
run_test() {
  docker exec -e TTL_PARITY=1 "$runner" go test -tags=e2e -run "^$1$" -count=1 -timeout=2m -v ./scripts/e2e
}
run_test TestPKI
docker rm -f "$db" >/dev/null
# The bundled Enterprise feature key allows one node. Use Community for clustering.
for node in "$db" "$peer"; do
  network=(--network "$runner" --network-alias peer)
  if [[ "$node" == "$db" ]]; then network=(--network "container:$runner"); fi
  docker run -d --name "$node" "${network[@]}" \
    -v "$PWD/scripts/e2e/cluster.conf:/etc/aerospike/aerospike.template.conf:ro" \
    aerospike/aerospike-server:latest >/dev/null
done
run_test TestCluster
