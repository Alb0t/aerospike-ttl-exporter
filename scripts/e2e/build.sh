#!/usr/bin/env bash
# Invoked in the Go container. Preserve race checks during coverage runs.
set -euo pipefail
if [[ -n "${GOCOVERDIR:-}" ]]; then
  set -- -cover -covermode=atomic "$@"
fi
# The runner owns the mounted checkout, so Git may reject status queries
# from the container user. Test binaries don't need revision metadata.
exec go build -buildvcs=false "$@" -o /tmp/exporter .
