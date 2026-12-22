#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/docker-go.sh

mkdir -p coverage
raw=$(mktemp -d coverage/raw.XXXXXXXX)
trap 'docker_go -- rm -rf "/src/$raw"' EXIT
docker_go -- go test -count=1 -covermode=atomic -coverprofile=coverage/unit.out ./...

# Each exporter writes its own atomic counters on graceful exit. Separate
# directories make missing profiles a hard failure even on a warm workspace.
for suite in e2e/run e2e/parity e2e/stress gen-stability-test; do
  name=${suite##*/}
  mkdir "$raw/$name"
  TTL_COVERDIR="/src/$raw/$name" bash "scripts/$suite.sh"
  if ! compgen -G "$raw/$name/covcounters.*" >/dev/null; then
    echo "No exporter coverage from $suite" >&2
    exit 1
  fi
done
docker_go -- bash scripts/coverage-report.sh "$raw"
