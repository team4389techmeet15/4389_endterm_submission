#!/usr/bin/env bash
# Builds the Swift library for the "apple-new-en-US" voice engine (DA-60):
# Apple's SpeechAnalyzer and SpeechTranscriber, which need the macOS 26 SDK or later to compile.
#
# Usage: scripts/build-voice-newapi-lib.sh <output dir>
# Then:  VOICE_NEWAPI_LIB_DIR=<output dir> ./scripts/build-macos-app.sh
#
# The library targets macOS 14, the app's floor. The new API sits behind availability checks, so
# its symbols are weak and the app still starts on macOS 14 and 15. Source paths are mapped so
# the checkout folder, which may contain a home folder name, never reaches the app (DA-18).
set -euo pipefail

out="${1:?usage: $0 <output dir>}"
repo_root="$(cd "$(dirname "$0")/.." && pwd -P)"
src="$repo_root/cmd/desktop/speechanalyzer/voice_newapi.swift"
mkdir -p "$out/lib"
out="$(cd "$out" && pwd -P)"

sdk_version="$(xcrun --sdk macosx --show-sdk-version)"
case "$sdk_version" in
  1[0-9].*|2[0-5].*) echo "the macOS SDK is $sdk_version; SpeechAnalyzer needs 26 or later" >&2; exit 1 ;;
esac

swiftc -O -parse-as-library -emit-library -static \
  -module-name ALVoiceNewAPI \
  -target arm64-apple-macos14.0 \
  -file-prefix-map "$repo_root=accesslayer" \
  "$src" -o "$out/lib/libalvoicenewapi.a"

if grep -qF "$repo_root" "$out/lib/libalvoicenewapi.a"; then
  echo "the library still contains the checkout path; refusing to continue" >&2
  exit 1
fi
echo "built $out/lib/libalvoicenewapi.a with the macOS $sdk_version SDK"
