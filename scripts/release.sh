#!/usr/bin/env bash
# release.sh — cut a release. The git tag is the single source of truth for the
# version: goreleaser injects it into main.buildVersion (see .goreleaser.yml), so
# there is no version string to hand-edit in source.
#
# Gates the release on a clean tree, gofmt, vet, and tests; refuses to reuse an
# existing tag; pushes the tag; then runs goreleaser.
#
# Usage: scripts/release.sh vX.Y.Z | --snapshot
set -euo pipefail

vers="${1:?usage: scripts/release.sh vX.Y.Z | --snapshot}"
cd "$(cd "$(dirname "$0")/.." && pwd)" # repo root

# Keep Git and SSH on the host. Cache the Go toolchain and builds across runs.
container=(docker run --rm -v "$PWD:/src" -w /src
  -v ttl-go:/go/pkg/mod -v ttl-build:/root/.cache/go-build
  -e GOTOOLCHAIN=auto --entrypoint sh)
image=goreleaser/goreleaser:v2.12.7

check_release() {
  "${container[@]}" "$image" -ec '
    git config --global --add safe.directory /src
    unformatted=$("$(go env GOROOT)/bin/gofmt" -l .)
    [ -z "$unformatted" ] || { echo "gofmt needed: $unformatted"; exit 1; }
    go vet ./...
    go test ./...
    goreleaser check
  '
}

if [[ "$vers" == --snapshot ]]; then
  check_release
  "${container[@]}" "$image" -ec '
    git config --global --add safe.directory /src
    goreleaser release --snapshot --clean
  '
  exit 0
fi
[[ "$vers" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "expected vX.Y.Z"; exit 1; }

[[ -z "$(git status --porcelain)" ]] || { echo "working tree dirty — commit or stash first"; exit 1; }

branch="$(git rev-parse --abbrev-ref HEAD)"
git fetch origin "${branch}" --quiet --no-tags
local_sha="$(git rev-parse HEAD)"
remote_sha="$(git rev-parse "origin/${branch}")"
if [[ "${local_sha}" != "${remote_sha}" ]]; then
  echo "local ${branch} (${local_sha:0:7}) != origin/${branch} (${remote_sha:0:7}) — pull or push first"
  exit 1
fi

existing_tags="$(git tag --points-at HEAD | grep '^v' || true)"
if [[ -n "${existing_tags}" ]]; then
  echo "HEAD already tagged: ${existing_tags//$'\n'/ }— bump a commit first"
  exit 1
fi
check_release
[[ -z "$(git status --porcelain)" ]] || { echo "working tree changed during checks"; exit 1; }
if [[ -z "${GITHUB_TOKEN:-}" ]]; then
  GITHUB_TOKEN=$(gh auth token) || { echo "Set GITHUB_TOKEN or log in with gh"; exit 1; }
fi
export GITHUB_TOKEN

git rev-parse "refs/tags/${vers}" >/dev/null 2>&1 && { echo "tag ${vers} already exists — bump the version"; exit 1; }

read -rp "release ${vers} from $(git rev-parse --short HEAD)? [y/N] " ans
[[ "${ans}" == "y" || "${ans}" == "Y" ]] || { echo "aborted"; exit 1; }

git tag -a "${vers}" -m "${vers}"
git push origin "${vers}"
"${container[@]}" -e GITHUB_TOKEN "$image" -ec '
  git config --global --add safe.directory /src
  goreleaser release --clean
'
