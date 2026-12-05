#!/usr/bin/env bash
# Start everything for local development in one terminal: the loopback helpers that are
# installed (scripts/start-helpers.sh), the Vite UI with live reload, and the app.
# Ctrl-C, or quitting the app, stops all of them.
set -euo pipefail

cd "$(dirname "$0")/.."

usage() {
  cat <<'EOF'
Usage: scripts/start-all.sh [--browser] [-- START-HELPERS OPTIONS...]

  (default)  Run the native app (go run -tags dev ./cmd/desktop) against Vite.
  --browser  Run the Go core as the devserver and open the UI in the default browser
             (http://127.0.0.1:5173/?backend=http). Data goes to ~/.cache/accesslayer-dev.

Helpers start when their program is found: tor, anvil, ollama, the privacy detector
(its venv and model, see docs/setup.md B6), and helios when HELIOS_EXECUTION_RPC is set.
Options after -- go to scripts/start-helpers.sh, for example:
  scripts/start-all.sh -- --claude
  scripts/start-all.sh -- --llama --llama-model ~/models/model.gguf
In the app, choose "My own" under Advanced for each helper and enter its address.
EOF
}

mode=app
while [ "$#" -gt 0 ]; do
  case "$1" in
    --browser) mode=browser; shift ;;
    --) shift; break ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done

if [ ! -d frontend/node_modules ]; then
  echo 'start-all: missing frontend/node_modules; run scripts/mac-setup.sh first' >&2
  exit 1
fi

up() { (exec 3<> "/dev/tcp/127.0.0.1/$1") 2> /dev/null; }
if up 5173; then
  echo 'start-all: 127.0.0.1:5173 is in use, probably another Vite (npm run dev); stop it first' >&2
  exit 1
fi

helpers=()
have() { command -v "$1" > /dev/null 2>&1; }
if have tor; then helpers+=(--tor); else echo 'start-all: tor not found, skipped (brew install tor)'; fi
if have anvil; then helpers+=(--anvil); else echo 'start-all: anvil not found, skipped (https://getfoundry.sh)'; fi
if have ollama; then helpers+=(--ollama); fi
if have helios && [ -n "${HELIOS_EXECUTION_RPC:-}" ]; then
  helpers+=(--helios --helios-execution-rpc "$HELIOS_EXECUTION_RPC")
fi
if [ -x "$HOME/.local/share/accesslayer-detector/venv/bin/python" ] &&
  [ -f "$HOME/models/redefiner-0.8b/model.safetensors" ]; then
  helpers+=(--detector)
fi
helpers+=("$@")

# Everything below runs in this script's process group, so one kill stops vite, go run's
# child and the helpers (start-helpers.sh also stops its own on TERM).
# shortcut: kill 0 also hits a parent in the same group, so run this from a terminal, not from another script.
trap 'trap - EXIT INT TERM; echo; echo "start-all: stopping..."; kill 0 2> /dev/null; wait' EXIT INT TERM

if [ "${#helpers[@]}" -gt 0 ]; then
  bash scripts/start-helpers.sh "${helpers[@]}" &
fi

npm --prefix frontend run dev &
vite=$!
for _ in $(seq 1 60); do
  up 5173 && break
  sleep 0.5
done
if ! up 5173 || ! kill -0 "$vite" 2> /dev/null; then
  echo 'start-all: Vite did not start on 127.0.0.1:5173' >&2
  exit 1
fi

if [ "$mode" = app ]; then
  # The app runs in the foreground: quitting it stops everything else.
  CGO_ENABLED=1 go run -tags dev ./cmd/desktop
else
  # The devserver build embeds frontend/dist, so a fresh checkout builds it once.
  [ -f frontend/dist/index.html ] || npm --prefix frontend run build
  go run -tags devserver ./cmd/desktop -data "$HOME/.cache/accesslayer-dev" &
  open 'http://127.0.0.1:5173/?backend=http'
  echo 'start-all: running. Press Ctrl-C to stop.'
  wait
fi
