#!/usr/bin/env bash
# Sync nested amcore-go submodules (playback, player, wrapperhost) onto a
# released root amcore-go tag (e.g. ./scripts/bump-submodules.sh v0.2.1) and
# verify vet + tests across all modules.
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <root-tag>   (example: $0 v0.2.1)" >&2
  exit 2
fi

ROOT_TAG="$1"
case "$ROOT_TAG" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  *)
    echo "error: root tag must look like vX.Y.Z, got: $ROOT_TAG" >&2
    exit 2
    ;;
esac

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
SUBMODULES=(playback player wrapperhost)

for mod in "${SUBMODULES[@]}"; do
  echo "=== bumping $mod -> github.com/AMDL-Web/amcore-go@$ROOT_TAG ==="
  (
    cd "$REPO_ROOT/$mod"
    go get "github.com/AMDL-Web/amcore-go@$ROOT_TAG"
    go mod tidy
    CGO_ENABLED=0 go vet ./...
    go test -race ./...
  )
done

echo "=== checking activity ==="
(
  cd "$REPO_ROOT/activity"
  CGO_ENABLED=0 go vet ./...
  go test -race ./...
)

echo "Done. Review 'git diff', open a PR, and tag updated submodules if needed."
