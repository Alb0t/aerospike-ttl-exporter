#!/usr/bin/env bash
# Invoked in the Go container. Preserve race checks during coverage runs.
set -euo pipefail
if [[ -n "${GOCOVERDIR:-}" ]]; then
  set -- -cover -covermode=atomic "$@"
fi
exec go build "$@" -o /tmp/exporter .
