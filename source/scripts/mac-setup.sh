#!/usr/bin/env bash
# Prepare a macOS arm64 checkout for the desktop build.
set -euo pipefail

cd "$(dirname "$0")/.."

usage() {
  cat <<'EOF'
Usage: scripts/mac-setup.sh [--check]

  --check  Check the Mac and required tools without changing anything.

Without --check, install repository hooks and JavaScript dependencies, install
Playwright Chromium and WebKit, and fetch the pinned app helpers into the build cache.
System tools must already be installed; see ../docs/README.md (Prerequisites).
EOF
}

case "${1:-}" in
  --help|-h) usage; exit 0 ;;
  --check|'') ;;
  *) usage >&2; exit 2 ;;
esac
[ "$#" -le 1 ] || { usage >&2; exit 2; }

fail=0
if [ "$(uname -s)" != Darwin ] || [ "$(uname -m)" != arm64 ]; then
  echo 'mac-setup: requires macOS on Apple silicon (arm64)' >&2
  fail=1
else
  version="$(sw_vers -productVersion)"
  major="${version%%.*}"
  if ! [[ "$major" =~ ^[0-9]+$ ]] || [ "$major" -lt 14 ]; then
    echo 'mac-setup: requires macOS 14 or newer' >&2
    fail=1
  fi
fi

for tool in git go node npm npx python3 clang codesign xcrun curl shasum perl exiftool; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "mac-setup: missing $tool (see Prerequisites in ../docs/README.md)" >&2
    fail=1
  fi
done
if command -v python3 >/dev/null 2>&1 && ! python3 -m pip --version >/dev/null 2>&1; then
  echo 'mac-setup: missing Python pip (see Prerequisites in ../docs/README.md)' >&2
  fail=1
fi
[ "$fail" -eq 0 ] || exit 1

if [ "${1:-}" = --check ]; then
  echo 'mac-setup: macOS and required tools are ready.'
  exit 0
fi

if [ -f scripts/install-hooks.sh ]; then
  bash scripts/install-hooks.sh
fi
echo 'mac-setup: installing frontend dependencies...'
npm --prefix frontend ci
echo 'mac-setup: installing wallet bridge dependencies...'
npm --prefix internal/walletbridge ci
echo 'mac-setup: installing Playwright Chromium and WebKit...'
npx --prefix frontend playwright install chromium webkit
echo 'mac-setup: fetching pinned helpers...'
bash scripts/fetch-helper-binaries.sh
echo 'mac-setup: ready. Run scripts/mac-test.sh for the local test suite.'
