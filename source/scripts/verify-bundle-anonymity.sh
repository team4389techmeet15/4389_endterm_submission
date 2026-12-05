#!/usr/bin/env bash
# Scans a packaged macOS .app bundle (and built frontend assets) for anonymity
# and build-path leaks across Mach-O load commands, decompressed __zdebug_* DWARF,
# Go buildinfo (`go version -m`), raw strings, plists, and frontend assets (DA-18).
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

export PATH="$HOME/.foundry/bin:/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"

target="${1:-$repo_root/build/AccessLayer.app}"
frontend_dir="${FRONTEND_DIR:-$repo_root/frontend/dist}"

if [ ! -e "$target" ]; then
  echo "ERROR: target bundle not found: $target (run scripts/build-macos-app.sh first)" >&2
  exit 2
fi

git_dir="$(cd "$repo_root" && git rev-parse --git-common-dir)"
case "$git_dir" in
  /* | [A-Za-z]:*) ;;
  *) git_dir="$repo_root/$git_dir" ;;
esac
denylist_file="$git_dir/info/anonymity-denylist"

# The model manifest and the exemption list pin upstream bytes by SHA-256 (proposed DA-49 in
# docs/decisions.md). A changed file, a new file or a new finding kind still fails.
args=(
  -target "$target"
  -denylist "$denylist_file"
  -require-denylist
  -check-home-paths
  -require-trimpath
  -model-manifest "$repo_root/scripts/detector/model-manifest.json"
  -exemptions "$repo_root/scripts/detector/scan-exemptions.tsv"
)
if [ -d "$frontend_dir" ]; then
  args+=(-frontend-dir "$frontend_dir")
fi

echo "Scanning packaged bundle for Mach-O, DWARF, buildinfo, plist, and asset leaks..."
go run ./cmd/scan-bundle "${args[@]}"
