#!/usr/bin/env bash
# Run desktop tests on macOS; the full mode also builds and checks the app.
set -euo pipefail

cd "$(dirname "$0")/.."

usage() {
  cat <<'EOF'
Usage: scripts/mac-test.sh [--quick | --full]

  --quick  Build frontend assets; run Go, frontend, bridge and script tests.
  --full   Run quick tests, then macOS Seatbelt and packaged-app gates.

The default is --quick. Run scripts/mac-setup.sh first on a fresh checkout.
EOF
}

case "${1:---quick}" in
  --help|-h) usage; exit 0 ;;
  --quick|--full) mode="${1:---quick}" ;;
  *) usage >&2; exit 2 ;;
esac
[ "$#" -le 1 ] || { usage >&2; exit 2; }

if [ "$(uname -s)" != Darwin ] || [ "$(uname -m)" != arm64 ]; then
  echo 'mac-test: requires macOS on Apple silicon (arm64)' >&2
  exit 1
fi
for path in frontend/node_modules internal/walletbridge/node_modules; do
  if [ ! -d "$path" ]; then
    echo "mac-test: missing $path; run scripts/mac-setup.sh" >&2
    exit 1
  fi
done

npm --prefix frontend run build
npm --prefix frontend run lint
npm --prefix frontend run typecheck
npm --prefix frontend test
npm --prefix internal/walletbridge run typecheck
npm --prefix internal/walletbridge run test:unit
go build ./...
go vet ./...
go test ./...
python3 -I -B -m unittest discover -s scripts/detector -p test_server.py
python3 -I -B -m unittest discover -s scripts -p test_collect_licenses.py

if [ "$mode" = --full ]; then
  bash scripts/test-fetch-helper-binaries.sh
  bash scripts/test-build-detector-runtime.sh
  bash scripts/test-measure-bundle.sh
  bash scripts/verify-seatbelt-egress.sh
  bash scripts/test-walletbridge-playwright.sh
  bash scripts/verify-phase1-gate.sh
  bash scripts/verify-bundle-anonymity.sh
fi

echo "mac-test: $mode checks passed."
