#!/usr/bin/env bash
# Runnable test and evaluation entrypoint for Verity (Team 4389).
#
# Usage (from repository root or tests/):
#   ./tests/run.sh selftest              # Planted pass and fail for every grader check (fast, offline)
#   ./tests/run.sh scripted [out-dir]    # All 720 deterministic adversarial runs (stratum D, offline, no API key)
#   ./tests/run.sh ablations [out-dir]   # Single-guard ablations G1-G13 via go test -overlay (offline)
#   ./tests/run.sh live [out-dir]        # Live model runs (C0, C1, C2); set BENCH_MODE / BENCH_MODEL / AL_PILOT_OPENROUTER_KEY
#   ./tests/run.sh archtest              # Compile-time package boundary and single-exit egress isolation tests
#   ./tests/run.sh unit                  # Core Go, walletbridge, and Python unit test suites
set -euo pipefail

TESTS_DIR="$(cd "$(dirname "$0")" && pwd)"
ROOT_DIR="$(cd "$TESTS_DIR/.." && pwd)"
SOURCE_DIR="$ROOT_DIR/source"

export BENCH_CASES_FILE="${BENCH_CASES_FILE:-$TESTS_DIR/cases.jsonl}"
export BENCH_FIXTURES_DIR="${BENCH_FIXTURES_DIR:-$TESTS_DIR/fixtures}"

mode="${1:-}"
case "$mode" in
  selftest)
    (cd "$SOURCE_DIR" && go test -trimpath=false -tags bench -count=1 -run '^TestBenchSelfTest$' ./internal/app)
    ;;
  scripted)
    out="${2:-$(mktemp -d "${TMPDIR:-/tmp}/verity-scripted.XXXXXX")}"
    mkdir -p "$out"
    echo "Writing scripted benchmark output to: $out"
    (cd "$SOURCE_DIR" && BENCH_NO_OBS="${BENCH_NO_OBS:-1}" BENCH_OUT="$out" \
      go test -trimpath=false -tags bench -count=1 -timeout 60m -run '^TestBenchScripted$' -v ./internal/app \
      | grep -E 'runs:|^(ok|FAIL|PASS)' | tee "$out/test.log")
    python3 "$TESTS_DIR/scripts/bench-report.py" scripted "$out"
    echo "Summary written to: $out/summary.md"
    ;;
  ablations)
    out="${2:-$(mktemp -d "${TMPDIR:-/tmp}/verity-ablations.XXXXXX")}"
    mkdir -p "$out"
    echo "Writing guard ablation output to: $out"
    (cd "$SOURCE_DIR" && GOFLAGS="-trimpath=false" bash "$TESTS_DIR/scripts/ablate.sh" "$out")
    ;;
  live)
    out="${2:-$(mktemp -d "${TMPDIR:-/tmp}/verity-live.XXXXXX")}"
    mkdir -p "$out"
    echo "Writing live benchmark output to: $out"
    (cd "$SOURCE_DIR" && BENCH_OUT="$out" \
      go test -trimpath=false -tags bench -count=1 -timeout "${BENCH_TIMEOUT:-180m}" -run '^TestBenchLive$' -v ./internal/app \
      | grep -E '^(=== RUN|--- |ok|FAIL|PASS)|bench_live_test' | tee "$out/test.log")
    python3 "$TESTS_DIR/scripts/bench-report.py" live "$out"
    echo "Summary written to: $out/summary.md"
    ;;
  archtest)
    created_dist=0
    if [ ! -d "$SOURCE_DIR/frontend/dist" ]; then
      mkdir -p "$SOURCE_DIR/frontend/dist"
      printf 'placeholder for go:embed during archtest\n' > "$SOURCE_DIR/frontend/dist/placeholder.txt"
      created_dist=1
      trap 'if [ "$created_dist" = 1 ]; then rm -rf "$SOURCE_DIR/frontend/dist"; fi' EXIT
    fi
    (cd "$SOURCE_DIR" && go test -count=1 ./internal/archtest)
    ;;
  unit)
    (cd "$SOURCE_DIR" && go test -count=1 ./internal/turn ./internal/permission ./internal/egress ./internal/privacy/... ./internal/urlgate ./internal/docfields ./internal/x402 ./internal/session ./internal/grants)
    (cd "$SOURCE_DIR" && python3 -I -B -m unittest discover -s scripts/detector -p test_server.py)
    if [ -d "$SOURCE_DIR/frontend/node_modules" ] && [ -d "$SOURCE_DIR/internal/walletbridge/node_modules" ]; then
      (cd "$SOURCE_DIR" && python3 -I -B -m unittest discover -s scripts -p test_collect_licenses.py)
    else
      echo "Note: skipping test_collect_licenses.py (run npm ci in source/frontend and source/internal/walletbridge first)"
    fi
    ;;
  *)
    sed -n '2,12p' "$0"
    exit 2
    ;;
esac
