#!/usr/bin/env bash
# Check or bump amcore-go (and its nested submodules) across downstream repos
# using released semver tags from AMDL-Web/amcore-go.
#
# Usage:
#   ./scripts/sync-downstreams.sh --check
#   ./scripts/sync-downstreams.sh --apply [--root /path/to/Projects] [--open-pr]
#
# Downstream repos (default sibling directories of amcore-go):
#   - apple-music-downloader (root + tools/temaridiff)
#   - ringo
#   - mygo-music-apple-music (helper/)
set -euo pipefail

MODE="check"
PROJECTS_ROOT=$(cd "$(dirname "$0")/../.." && pwd)
OPEN_PR=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --apply) MODE="apply" ;;
    --root)
      shift
      PROJECTS_ROOT="$1"
      ;;
    --open-pr) OPEN_PR=1 ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "unknown option: $1" >&2
      exit 2
      ;;
  esac
  shift
done

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
git -C "$REPO_ROOT" fetch --tags origin --quiet 2>/dev/null || true

latest_tag() {
  local pattern="$1"
  git -C "$REPO_ROOT" tag --list "$pattern" --sort=-v:refname | head -n 1
}

ROOT_VER=$(latest_tag 'v[0-9]*')
ACTIVITY_VER=$(latest_tag 'activity/v[0-9]*' | sed 's|^activity/||')
PLAYBACK_VER=$(latest_tag 'playback/v[0-9]*' | sed 's|^playback/||')
PLAYER_VER=$(latest_tag 'player/v[0-9]*' | sed 's|^player/||')
WRAPPERHOST_VER=$(latest_tag 'wrapperhost/v[0-9]*' | sed 's|^wrapperhost/||')

echo "Latest amcore-go tags:"
echo "  amcore-go:             ${ROOT_VER:-none}"
echo "  amcore-go/activity:    ${ACTIVITY_VER:-none}"
echo "  amcore-go/playback:    ${PLAYBACK_VER:-none}"
echo "  amcore-go/player:      ${PLAYER_VER:-none}"
echo "  amcore-go/wrapperhost: ${WRAPPERHOST_VER:-none}"

check_or_bump_mod() {
  local repo_name="$1"
  local mod_dir="$2"
  local go_mod="$mod_dir/go.mod"
  if [ ! -f "$go_mod" ]; then
    echo "  [skip] missing $go_mod"
    return 0
  fi

  local pkgs=()
  local drift=0
  local spec
  for spec in \
    "github.com/AMDL-Web/amcore-go:$ROOT_VER" \
    "github.com/AMDL-Web/amcore-go/activity:$ACTIVITY_VER" \
    "github.com/AMDL-Web/amcore-go/playback:$PLAYBACK_VER" \
    "github.com/AMDL-Web/amcore-go/player:$PLAYER_VER" \
    "github.com/AMDL-Web/amcore-go/wrapperhost:$WRAPPERHOST_VER"; do
    local mod_path="${spec%%:*}"
    local want="${spec#*:}"
    [ -z "$want" ] && continue
    local cur
    cur=$(awk -v m="$mod_path" '$1 == m { print $2; exit }' "$go_mod")
    [ -z "$cur" ] && continue
    if [ "$cur" != "$want" ]; then
      echo "  [drift] $repo_name (${mod_dir#"$PROJECTS_ROOT/"}): $mod_path $cur -> $want"
      pkgs+=("${mod_path}@${want}")
      drift=1
    else
      echo "  [ok]    $repo_name (${mod_dir#"$PROJECTS_ROOT/"}): $mod_path $cur"
    fi
  done

  if [ "$MODE" = "apply" ] && [ "$drift" -eq 1 ]; then
    (
      cd "$mod_dir"
      go get "${pkgs[@]}"
      go mod tidy
      go vet ./...
    )
  fi
}

echo ""
echo "=== Checking downstream modules under $PROJECTS_ROOT ==="
check_or_bump_mod "apple-music-downloader" "$PROJECTS_ROOT/apple-music-downloader"
if [ -f "$PROJECTS_ROOT/apple-music-downloader/tools/temaridiff/go.mod" ]; then
  if [ "$MODE" = "apply" ]; then
    (cd "$PROJECTS_ROOT/apple-music-downloader/tools/temaridiff" && go mod tidy && go test -count=1 ./...)
  else
    check_or_bump_mod "apple-music-downloader(temaridiff)" "$PROJECTS_ROOT/apple-music-downloader/tools/temaridiff"
  fi
fi
check_or_bump_mod "ringo" "$PROJECTS_ROOT/ringo"
check_or_bump_mod "mygo-music-apple-music" "$PROJECTS_ROOT/mygo-music-apple-music/helper"

if [ "$OPEN_PR" -eq 1 ] && [ "$MODE" = "apply" ]; then
  echo ""
  echo "Applied bumps locally. Review diffs, commit with -s, and open PRs via 'gh pr create'."
fi
