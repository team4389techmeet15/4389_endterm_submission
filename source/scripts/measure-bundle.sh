#!/usr/bin/env bash
# The backticks in single quotes are Markdown, not command substitutions.
# shellcheck disable=SC2016
# Writes a Markdown table of the size of each part of a packaged app bundle
# (docs/design/configuration.md, section 11.4). Each value is the exact sum of `stat -f %z`
# over the regular files of the part, so a link counts once, through the file it names.
# Every size in a doc comes from this script's output (Rule Book 3.11.4).
# Usage: scripts/measure-bundle.sh [path/to/AccessLayer.app] [out.md]
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
app="${1:-$repo_root/build/AccessLayer.app}"
out="${2:-$repo_root/docs/results/bundle-size.md}"

die() {
  printf 'measure-bundle: %s\n' "$*" >&2
  exit 1
}

[ -d "$app" ] || die "not a folder: $app (run scripts/build-macos-app.sh first)"
app="$(cd "$app" && pwd -P)"
helper="$app/Contents/Helpers/AccessLayer Helpers.app/Contents"
detector="$app/Contents/Resources/detector"

# measure NAME FIND-ARGS...: prints "<bytes> <files>" for the regular files that find selects.
measure() {
  local name="$1"
  shift
  find "$@" -type f -print0 | xargs -0 stat -f %z | awk -v n="$name" '
    { bytes += $1; files++ }
    END { if (files == 0) { print "no files: " n > "/dev/stderr"; exit 1 } print bytes + 0, files + 0 }'
}

# need PATH...: fails unless each path exists.
need() {
  local p
  for p in "$@"; do
    [ -e "$p" ] || die "the bundle has no ${p#"$app/"}"
  done
}

tor_parts=("$helper/MacOS/tor" "$helper/Resources/tor")
for lib in "$helper/MacOS/"*.dylib; do
  [ -e "$lib" ] && tor_parts+=("$lib")
done
need "$app/Contents/MacOS/accesslayer" "$helper/MacOS/helperhost" "${tor_parts[@]}" "$helper/MacOS/anvil" \
  "$helper/MacOS/helios" "$detector/python" "$detector/model" "$app/Contents/Resources/licenses"
packages=("$detector/python/lib/"python3.*/site-packages)
need "${packages[0]}"

rows=()
add() {
  local label="$1" what="$2" sum
  shift 2
  sum="$(measure "$label" "$@")" || die "cannot measure $label"
  rows+=("$label|${sum% *}|${sum#* }|$what")
}
add "Main executable" '`Contents/MacOS/accesslayer`' "$app/Contents/MacOS/accesslayer"
add "Helper host" '`Helpers/AccessLayer Helpers.app/Contents/MacOS/helperhost`' "$helper/MacOS/helperhost"
add "Tor" '`tor`, its libraries in the helper `MacOS` folder, and `Resources/tor`' "${tor_parts[@]}"
add "Anvil" '`anvil` in the helper `MacOS` folder' "$helper/MacOS/anvil"
add "Helios" '`helios` in the helper `MacOS` folder' "$helper/MacOS/helios"
add "Python runtime" '`Resources/detector/python` without `site-packages`' "$detector/python" -not -path '*/lib/python3.*/site-packages/*'
add "Python packages" '`site-packages` of the detector Python' "${packages[@]}"
add "Detector model" '`Resources/detector/model`' "$detector/model"
add "License notices" '`Resources/licenses`' "$app/Contents/Resources/licenses"
add "Whole bundle" 'every regular file in the app bundle' "$app"

# The header never names a folder outside the repository, which could hold a user name.
commit="$(git -C "$repo_root" rev-parse HEAD)"
if [ -n "$(git -C "$repo_root" status --porcelain --untracked-files=no)" ]; then
  commit="$commit, with uncommitted changes"
fi
case "$out" in
  "$repo_root"/*) shown_out="${out#"$repo_root/"}" ;;
  /*) shown_out="${out##*/}" ;;
  *) shown_out="$out" ;;
esac

tmp="$(mktemp "${TMPDIR:-/tmp}/bundle-size.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
{
  echo "# Bundle size"
  echo
  echo "Command: \`scripts/measure-bundle.sh path/to/${app##*/} $shown_out\`"
  echo
  echo "Commit: \`$commit\`"
  echo
  echo "This file is the output of the command above, run on a bundle that \`scripts/build-macos-app.sh\` built from that commit."
  echo "Each value is the sum of \`stat -f %z\` over the regular files of the part."
  echo "A link counts once, through the file it names."
  echo "MiB is bytes divided by 1048576, rounded to two places."
  echo
  echo "| Part | Bytes | MiB | Files | What it holds |"
  echo "| --- | ---: | ---: | ---: | --- |"
  for r in "${rows[@]}"; do
    IFS='|' read -r label bytes files what <<< "$r"
    awk -v l="$label" -v b="$bytes" -v f="$files" -v w="$what" \
      'BEGIN { printf "| %s | %d | %.2f | %d | %s |\n", l, b, b / 1048576, f, w }'
  done
} > "$tmp"
mkdir -p "$(dirname "$out")"
mv "$tmp" "$out"
trap - EXIT
echo "Wrote $shown_out"
