#!/usr/bin/env bash
# Core flow, from a fresh Apple silicon Mac to the running app with a local model:
# system tools, repository setup, the packaged app (which bundles Tor, Anvil, Helios and
# the privacy detector), Ollama with a model, then the app itself. Safe to run again.
set -euo pipefail
cd "$(dirname "$0")/.."

MODEL="${OLLAMA_MODEL:-qwen3.5:4b}"
APP="$PWD/build/AccessLayer.app"

case "${1:-}" in
  -h|--help)
    cat <<EOF
Usage: scripts/setup-core.sh

Installs Xcode Command Line Tools, Homebrew, go, node, python, exiftool and ollama,
prepares the repository (scripts/mac-setup.sh), builds build/AccessLayer.app,
starts Ollama as a login service, pulls the model, and opens the app.

  OLLAMA_MODEL  Ollama model to pull (default: qwen3.5:4b)

Optional parts (web search, llama-server, own detector, Claude companion):
scripts/setup-optional.sh
EOF
    exit 0 ;;
  '') ;;
  *) echo "setup-core: unknown option $1 (see --help)" >&2; exit 2 ;;
esac

step() { printf '\n==> %s\n' "$*"; }
die() { echo "setup-core: $*" >&2; exit 1; }

step "Checking the Mac"
[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || die "needs macOS on Apple silicon"
[ "$(sw_vers -productVersion | cut -d. -f1)" -ge 14 ] || die "needs macOS 14 or newer"
if ! xcode-select -p > /dev/null 2>&1; then
  xcode-select --install || true
  die "finish the Command Line Tools install in the window that opened, then run this again"
fi

step "Homebrew"
if ! command -v brew > /dev/null 2>&1; then
  /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
fi
eval "$(/opt/homebrew/bin/brew shellenv)"

step "System tools"
for pair in go:go node:node python3:python exiftool:exiftool ollama:ollama; do
  command -v "${pair%%:*}" > /dev/null 2>&1 || brew install "${pair#*:}"
done

step "Repository: hooks, npm packages, Playwright, pinned helpers"
bash scripts/mac-setup.sh

step "Building the app"
if pgrep -f "$APP/Contents/MacOS/" > /dev/null; then
  # The build replaces the bundle, so the running copy quits first.
  osascript -e "quit app \"$APP\"" || true
  for _ in $(seq 1 30); do pgrep -f "$APP/Contents/MacOS/" > /dev/null || break; sleep 0.5; done
fi
bash scripts/build-macos-app.sh

step "Ollama on 127.0.0.1:11434"
# A login service, so the model server is up whenever the app is.
curl -fsS http://127.0.0.1:11434/api/version > /dev/null 2>&1 || brew services start ollama
for _ in $(seq 1 40); do curl -fsS http://127.0.0.1:11434/api/version > /dev/null 2>&1 && break; sleep 0.5; done
curl -fsS http://127.0.0.1:11434/api/version > /dev/null || die "Ollama did not start; see: brew services info ollama"
ollama pull "$MODEL"

step "Starting the app"
open "$APP"

cat <<EOF

Done. In the app's setup:
  1. Assistant: Ollama, Base URL http://127.0.0.1:11434/v1, Check connection,
     pick Model ID $MODEL (the test prompt is sent by itself), Continue.
  2. Network: the Sepolia public endpoint preset.
  3. Wallet: connect a browser wallet holding Sepolia test funds, or watch an address.
Optional parts: scripts/setup-optional.sh
EOF
