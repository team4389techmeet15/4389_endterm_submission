#!/usr/bin/env bash
# Puts the privacy detector model into the iOS app (Proposal DA-123, docs/design/mobile.md, section 8).
#
#   scripts/build-ios-detector.sh fetch          download the release in scripts/detector/mobile-model.lock
#                                                into mobile/ios/build/detector, with your own gh login
#   scripts/build-ios-detector.sh copy <app dir> [<core out dir>]
#                                                copy it and the compiled Metal shaders into the app
#                                                bundle (the Xcode build runs this)
#
# The model is built by the GitHub workflow .github/workflows/mobile-detector.yml and attached to a
# release of this private repository; nothing is quantized on this computer. Every file is checked
# against the SHA-256 in the lock file. A build without the model has no detector: the app says
# that the detector is not included, and chat still works.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
lock="$root/scripts/detector/mobile-model.lock"
dir="$root/mobile/ios/build/detector"
files=(detector-backbone.gguf detector-head.safetensors detector-meta.json)

check() {
  local f want got
  for f in "${files[@]}"; do
    want="$(awk -v f="$f" '$2 == f {print $1}' "$lock")"
    [ -n "$want" ] || { echo "no SHA-256 for $f in $lock" >&2; return 1; }
    [ -f "$1/$f" ] || { echo "missing $f" >&2; return 1; }
    got="$(shasum -a 256 "$1/$f" | cut -d' ' -f1)"
    [ "$got" = "$want" ] || { echo "$f: SHA-256 $got, want $want" >&2; return 1; }
  done
}

case "${1:-}" in
  fetch)
    tag="$(awk '$1 == "tag" {print $2}' "$lock")"
    repo="$(awk '$1 == "repo" {print $2}' "$lock")"
    [ -n "$tag" ] && [ -n "$repo" ] || { echo "the lock names no release yet: run the mobile-detector workflow and fill $lock" >&2; exit 1; }
    mkdir -p "$dir"
    for f in "${files[@]}"; do
      gh release download "$tag" -R "$repo" -p "$f" -D "$dir" --clobber
    done
    check "$dir"
    echo "detector model in $dir"
    ;;
  copy)
    app="${2:?app dir}"
    if ! check "$dir" 2>/dev/null; then
      echo "warning: no checked detector model in $dir; the app is built without the detector"
      exit 0
    fi
    mkdir -p "$app/detector"
    for f in "${files[@]}"; do
      install -m 0644 "$dir/$f" "$app/detector/$f"
    done
    # llama.cpp finds its compiled Metal shaders in the app folder. scripts/build-ios-core.sh
    # writes them to its output folder: the third argument, or $DERIVED_FILE_DIR/go in Xcode.
    metallib="${3:-${DERIVED_FILE_DIR:?give the build-ios-core.sh output folder}/go}/default.metallib"
    [ -f "$metallib" ] || { echo "no $metallib: run scripts/build-ios-core.sh first" >&2; exit 1; }
    install -m 0644 "$metallib" "$app/default.metallib"
    ;;
  *)
    echo "usage: $0 fetch | copy <app dir>" >&2
    exit 2
    ;;
esac
