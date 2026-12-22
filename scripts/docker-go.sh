# Source from the repository root. Arguments before the image are Docker options.
docker_go() {
  local -a options=(--rm)
  while [[ "$1" != -- ]]; do
    options+=("$1")
    shift
  done
  shift
  if [[ -n "${TTL_COVERDIR:-}" ]]; then
    options+=(-e "GOCOVERDIR=$TTL_COVERDIR")
  fi
  docker run -v "$PWD:/src" -w /src \
    -v ttl-exporter-mod:/go/pkg/mod -v ttl-exporter-build:/root/.cache/go-build \
    "${options[@]}" golang:1.26 "$@"
}
