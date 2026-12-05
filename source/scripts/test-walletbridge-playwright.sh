#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/al-walletbridge-pw.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "[walletbridge] typechecking and verifying the committed bundle matches web/src..."
npm --prefix internal/walletbridge run typecheck
# Run from the package directory: esbuild writes source-path comments relative to its cwd.
(cd internal/walletbridge && npx esbuild web/src/bridge.ts \
  --bundle --format=iife --target=es2022 --platform=browser --log-level=warning \
  --outfile="$TMP_DIR/app.js")
if ! cmp -s "$TMP_DIR/app.js" internal/walletbridge/embedded/app.js; then
  echo "[walletbridge] embedded/app.js is stale; run: npm --prefix internal/walletbridge run build" >&2
  exit 1
fi
(cd internal/walletbridge && npx esbuild web/src/engine.ts \
  --bundle --format=iife --target=es2022 --platform=browser --log-level=warning \
  --outfile="$TMP_DIR/engine.js")
if ! cmp -s "$TMP_DIR/engine.js" internal/walletbridge/embedded/engine.js; then
  echo "[walletbridge] embedded/engine.js is stale; run: npm --prefix internal/walletbridge run build" >&2
  exit 1
fi
(cd internal/walletbridge && node build-railgun.mjs web/src/railgun.ts "$TMP_DIR/railgun.js")
if ! cmp -s "$TMP_DIR/railgun.js" internal/walletbridge/embedded/railgun.js; then
  echo "[walletbridge] embedded/railgun.js is stale; run: npm --prefix internal/walletbridge run build" >&2
  exit 1
fi

echo "[walletbridge] compiling Playwright bridge harness (with -race)..."
HARNESS_BIN="$TMP_DIR/walletbridge-harness"
go test -race -c -tags playwright -o "$HARNESS_BIN" ./internal/walletbridge

echo "[walletbridge] running Playwright suite against live 127.0.0.1:42871 bridge..."
AL_WALLETBRIDGE_HARNESS_BIN="$HARNESS_BIN" npm --prefix internal/walletbridge run test:playwright
