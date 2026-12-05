#!/usr/bin/env bash
# Companion launcher for optional local helper processes outside the macOS .app bundle.
#
# Access Layer keeps os/exec banned inside production Go code (DA-17) and runs inside
# the macOS App Sandbox (DA-20). Use this script in a separate terminal to start any
# optional local loopback helpers (tor, anvil, helios, llama-server, Ollama, privacy detector,
# the Claude Code companion) strictly bound to 127.0.0.1 so the desktop app can probe and
# connect to them over loopback.

set -euo pipefail

LOOPBACK_IP="127.0.0.1"

START_TOR=0
START_ANVIL=0
START_HELIOS=0
START_LLAMA=0
START_OLLAMA=0
START_CLAUDE=0
START_DETECTOR=0
SHOW_STATUS=0

TOR_PORT="9050"
ANVIL_PORT="8545"
HELIOS_PORT="8546"
LLAMA_PORT="8080"
OLLAMA_PORT="11434"
TOR_HTTP_PORT="9080"
# Fixed by cmd/claude-companion so Verity recognises it as a hosted relay.
CLAUDE_COMPANION_PORT="42874"
DETECTOR_PORT="42873"

# Empty means Anvil's own default (31337). Passing --chain-id pins it even after Verity
# resets the node to a Sepolia fork for simulation, which then fails the fork chain check.
ANVIL_CHAIN_ID=""
ANVIL_FORK_URL=""

HELIOS_NETWORK="sepolia"
HELIOS_EXECUTION_RPC=""
HELIOS_CONSENSUS_RPC="https://www.lightclientdata.org"

LLAMA_MODEL=""
LLAMA_ALIAS=""

DETECTOR_MODEL="${HOME}/models/redefiner-0.8b"
DETECTOR_PYTHON="${HOME}/.local/share/accesslayer-detector/venv/bin/python"
DETECTOR_TOKEN_FILE="${HOME}/.local/state/accesslayer-detector/pairing-token"

PIDS=()
TMP_DIRS=()

usage() {
  cat <<'EOF'
Usage: scripts/start-helpers.sh [OPTIONS]

Starts optional local helper daemons outside the Access Layer .app bundle,
strictly bound to loopback 127.0.0.1. Press Ctrl-C to stop all helpers started
by this script.

Helper flags (combine any subset):
  --tor                           Start local Tor SOCKS5 proxy with IsolateSOCKSAuth
  --anvil                         Start local Foundry Anvil node
  --helios                        Start local Helios light client (Sepolia)
  --llama                         Start local llama-server (requires --llama-model)
  --ollama                        Start the Ollama server (`ollama serve`), unless one already answers
  --claude                        Start the Claude Code companion on 127.0.0.1:42874. It runs
                                  your installed, signed-in, unmodified `claude` CLI with its
                                  tools, hooks, MCP servers, CLAUDE.md and telemetry off.
                                  With --tor, its traffic goes through Tor's HTTP tunnel.
  --detector                      Start the local privacy detector (docs/reference/REDACTION-RESULTS.md)
  --status                        Probe local 127.0.0.1 ports and exit without starting daemons

Port options (1..65535, always bound to 127.0.0.1):
  --tor-port PORT                 Tor SOCKS5 port (default: 9050)
  --anvil-port PORT               Anvil JSON-RPC port (default: 8545)
  --helios-port PORT              Helios JSON-RPC port (default: 8546)
  --llama-port PORT               llama-server HTTP port (default: 8080)
  --ollama-port PORT              Ollama HTTP port (default: 11434)
  --tor-http-port PORT            Tor HTTP CONNECT tunnel port used by --claude (default: 9080)
  --detector-port PORT            Privacy detector port (default: 42873)

Helper-specific options:
  --anvil-chain-id ID             Pin the Anvil chain ID (default: unset, Anvil uses 31337;
                                  leave unset for a simulation node so Sepolia forks keep 11155111)
  --anvil-fork-url URL            Optional upstream fork URL (for example the sim-relay URL)
  --helios-execution-rpc URL      Execution RPC URL required when using --helios
  --helios-consensus-rpc URL      Consensus RPC URL (default: https://www.lightclientdata.org)
  --helios-network NAME           Helios network (default: sepolia; mainnet is refused)
  --llama-model PATH              GGUF model file path required when using --llama
  --llama-alias NAME              Optional --alias value exposed by llama-server
  --detector-model DIR            Folder with exactly the files of scripts/detector/model-manifest.json
                                  (default: ~/models/redefiner-0.8b)
  --detector-python PATH          Python with the detector requirements
                                  (default: ~/.local/share/accesslayer-detector/venv/bin/python)

Examples:
  scripts/start-helpers.sh --status
  scripts/start-helpers.sh --tor --anvil
  scripts/start-helpers.sh --claude --tor
  scripts/start-helpers.sh --ollama
  scripts/start-helpers.sh --llama --llama-model ~/models/qwen2.5-1.5b-instruct-q4_k_m.gguf --llama-alias qwen2.5-1.5b
EOF
}

validate_port() {
  local label="$1"
  local val="$2"
  case "$val" in
    ''|*[!0-9]*|0*)
      echo "error: $label must be an integer port between 1 and 65535 (got '$val')" >&2
      exit 2
      ;;
  esac
  if [ "$val" -lt 1 ] || [ "$val" -gt 65535 ]; then
    echo "error: $label must be between 1 and 65535 (got '$val')" >&2
    exit 2
  fi
}

require_bin() {
  local bin="$1"
  local hint="$2"
  if ! command -v "$bin" > /dev/null 2>&1; then
    echo "error: '$bin' not found on PATH. $hint" >&2
    exit 1
  fi
}

probe_port() {
  local name="$1"
  local port="$2"
  if command -v nc > /dev/null 2>&1; then
    if nc -z -w 1 "$LOOPBACK_IP" "$port" > /dev/null 2>&1; then
      printf '%-14s %s:%s  UP\n' "$name" "$LOOPBACK_IP" "$port"
      return 0
    fi
  elif (exec 3<>"/dev/tcp/${LOOPBACK_IP}/${port}") > /dev/null 2>&1; then
    printf '%-14s %s:%s  UP\n' "$name" "$LOOPBACK_IP" "$port"
    return 0
  fi
  printf '%-14s %s:%s  DOWN\n' "$name" "$LOOPBACK_IP" "$port"
}

cleanup() {
  local pid
  if [ "${#PIDS[@]}" -gt 0 ]; then
    echo ""
    echo "Stopping helper processes..."
    for pid in "${PIDS[@]}"; do
      if kill -0 "$pid" 2> /dev/null; then
        kill "$pid" 2> /dev/null || true
      fi
    done
    wait 2> /dev/null || true
  fi
  local dir
  if [ "${#TMP_DIRS[@]}" -gt 0 ]; then
    for dir in "${TMP_DIRS[@]}"; do
      rm -rf "$dir" 2> /dev/null || true
    done
  fi
}

if [ "$#" -eq 0 ]; then
  usage
  exit 0
fi

while [ "$#" -gt 0 ]; do
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --status)
      SHOW_STATUS=1
      shift
      ;;
    --tor)
      START_TOR=1
      shift
      ;;
    --anvil)
      START_ANVIL=1
      shift
      ;;
    --helios)
      START_HELIOS=1
      shift
      ;;
    --detector)
      START_DETECTOR=1
      shift
      ;;
    --detector-port)
      [ "$#" -ge 2 ] || { echo "error: --detector-port requires a value" >&2; exit 2; }
      DETECTOR_PORT="$2"
      shift 2
      ;;
    --detector-model)
      [ "$#" -ge 2 ] || { echo "error: --detector-model requires a value" >&2; exit 2; }
      DETECTOR_MODEL="$2"
      shift 2
      ;;
    --detector-python)
      [ "$#" -ge 2 ] || { echo "error: --detector-python requires a value" >&2; exit 2; }
      DETECTOR_PYTHON="$2"
      shift 2
      ;;
    --ollama)
      START_OLLAMA=1
      shift
      ;;
    --llama)
      START_LLAMA=1
      shift
      ;;
    --claude)
      START_CLAUDE=1
      shift
      ;;
    --tor-http-port)
      [ "$#" -ge 2 ] || { echo "error: --tor-http-port requires a value" >&2; exit 2; }
      TOR_HTTP_PORT="$2"
      shift 2
      ;;
    --tor-port)
      [ "$#" -ge 2 ] || { echo "error: --tor-port requires a value" >&2; exit 2; }
      TOR_PORT="$2"
      shift 2
      ;;
    --anvil-port)
      [ "$#" -ge 2 ] || { echo "error: --anvil-port requires a value" >&2; exit 2; }
      ANVIL_PORT="$2"
      shift 2
      ;;
    --helios-port)
      [ "$#" -ge 2 ] || { echo "error: --helios-port requires a value" >&2; exit 2; }
      HELIOS_PORT="$2"
      shift 2
      ;;
    --ollama-port)
      [ "$#" -ge 2 ] || { echo "error: --ollama-port requires a value" >&2; exit 2; }
      OLLAMA_PORT="$2"
      shift 2
      ;;
    --llama-port)
      [ "$#" -ge 2 ] || { echo "error: --llama-port requires a value" >&2; exit 2; }
      LLAMA_PORT="$2"
      shift 2
      ;;
    --anvil-chain-id)
      [ "$#" -ge 2 ] || { echo "error: --anvil-chain-id requires a value" >&2; exit 2; }
      ANVIL_CHAIN_ID="$2"
      shift 2
      ;;
    --anvil-fork-url)
      [ "$#" -ge 2 ] || { echo "error: --anvil-fork-url requires a value" >&2; exit 2; }
      ANVIL_FORK_URL="$2"
      shift 2
      ;;
    --helios-execution-rpc)
      [ "$#" -ge 2 ] || { echo "error: --helios-execution-rpc requires a value" >&2; exit 2; }
      HELIOS_EXECUTION_RPC="$2"
      shift 2
      ;;
    --helios-consensus-rpc)
      [ "$#" -ge 2 ] || { echo "error: --helios-consensus-rpc requires a value" >&2; exit 2; }
      HELIOS_CONSENSUS_RPC="$2"
      shift 2
      ;;
    --helios-network)
      [ "$#" -ge 2 ] || { echo "error: --helios-network requires a value" >&2; exit 2; }
      HELIOS_NETWORK="$2"
      shift 2
      ;;
    --llama-model)
      [ "$#" -ge 2 ] || { echo "error: --llama-model requires a value" >&2; exit 2; }
      LLAMA_MODEL="$2"
      shift 2
      ;;
    --llama-alias)
      [ "$#" -ge 2 ] || { echo "error: --llama-alias requires a value" >&2; exit 2; }
      LLAMA_ALIAS="$2"
      shift 2
      ;;
    *)
      echo "error: unknown option '$1'" >&2
      usage >&2
      exit 2
      ;;
  esac
done

validate_port "--tor-port" "$TOR_PORT"
validate_port "--anvil-port" "$ANVIL_PORT"
validate_port "--helios-port" "$HELIOS_PORT"
validate_port "--llama-port" "$LLAMA_PORT"
validate_port "--ollama-port" "$OLLAMA_PORT"
validate_port "--tor-http-port" "$TOR_HTTP_PORT"
validate_port "--detector-port" "$DETECTOR_PORT"

if [ "$SHOW_STATUS" -eq 1 ]; then
  probe_port "tor" "$TOR_PORT"
  probe_port "anvil" "$ANVIL_PORT"
  probe_port "helios" "$HELIOS_PORT"
  probe_port "llama-server" "$LLAMA_PORT"
  probe_port "ollama" "$OLLAMA_PORT"
  probe_port "tor-http" "$TOR_HTTP_PORT"
  probe_port "claude-comp" "$CLAUDE_COMPANION_PORT"
  probe_port "privacy detector" "$DETECTOR_PORT"
  exit 0
fi

if [ "$START_TOR" -eq 0 ] && [ "$START_ANVIL" -eq 0 ] && [ "$START_HELIOS" -eq 0 ] && [ "$START_LLAMA" -eq 0 ] && [ "$START_OLLAMA" -eq 0 ] && [ "$START_DETECTOR" -eq 0 ] && [ "$START_CLAUDE" -eq 0 ]; then
  echo "error: select at least one helper (--tor, --anvil, --helios, --llama, --ollama, --detector, --claude) or --status" >&2
  exit 2
fi

trap cleanup INT TERM EXIT

if [ "$START_TOR" -eq 1 ]; then
  require_bin "tor" "Install with: brew install tor"
  TOR_DATA_DIR="$(mktemp -d "${TMPDIR:-/tmp}/accesslayer-tor.XXXXXX")"
  chmod 700 "$TOR_DATA_DIR"
  TMP_DIRS+=("$TOR_DATA_DIR")
  TOR_ARGS=(--SocksPort "${LOOPBACK_IP}:${TOR_PORT} IsolateSOCKSAuth")
  if [ "$START_CLAUDE" -eq 1 ]; then
    # Claude Code supports HTTP(S) proxies but not SOCKS, so give it Tor's HTTP CONNECT
    # tunnel (HTTPTunnelPort) instead.
    TOR_ARGS+=(--HTTPTunnelPort "${LOOPBACK_IP}:${TOR_HTTP_PORT}")
    echo "Starting tor SOCKS5 on ${LOOPBACK_IP}:${TOR_PORT} (IsolateSOCKSAuth) and HTTP tunnel on ${LOOPBACK_IP}:${TOR_HTTP_PORT}..."
  else
    echo "Starting tor SOCKS5 on ${LOOPBACK_IP}:${TOR_PORT} (IsolateSOCKSAuth)..."
  fi
  tor \
    "${TOR_ARGS[@]}" \
    --DataDirectory "$TOR_DATA_DIR" \
    --AvoidDiskWrites 1 &
  PIDS+=("$!")
fi

if [ "$START_ANVIL" -eq 1 ]; then
  require_bin "anvil" "Install Foundry from https://getfoundry.sh"
  case "$ANVIL_CHAIN_ID" in
    '')
      ;;
    1)
      echo "error: Ethereum mainnet (chain ID 1) is refused (DA-13)" >&2
      exit 2
      ;;
    *[!0-9]*)
      echo "error: --anvil-chain-id must be a positive integer" >&2
      exit 2
      ;;
  esac
  anvil_args=(--host "$LOOPBACK_IP" --port "$ANVIL_PORT")
  if [ -n "$ANVIL_CHAIN_ID" ]; then
    anvil_args+=(--chain-id "$ANVIL_CHAIN_ID")
  fi
  if [ -n "$ANVIL_FORK_URL" ]; then
    anvil_args+=(--fork-url "$ANVIL_FORK_URL")
  fi
  echo "Starting anvil on http://${LOOPBACK_IP}:${ANVIL_PORT} (chain-id=${ANVIL_CHAIN_ID:-Anvil default 31337})..."
  anvil "${anvil_args[@]}" &
  PIDS+=("$!")
fi

if [ "$START_HELIOS" -eq 1 ]; then
  require_bin "helios" "Install Helios from https://github.com/a16z/helios"
  if [ "$HELIOS_NETWORK" = "mainnet" ]; then
    echo "error: Ethereum mainnet is refused (DA-13); use sepolia" >&2
    exit 2
  fi
  if [ -z "$HELIOS_EXECUTION_RPC" ]; then
    echo "error: --helios requires --helios-execution-rpc URL" >&2
    exit 2
  fi
  echo "Starting helios (${HELIOS_NETWORK}) on http://${LOOPBACK_IP}:${HELIOS_PORT}..."
  helios ethereum \
    --network "$HELIOS_NETWORK" \
    --rpc-bind-ip "$LOOPBACK_IP" \
    --rpc-port "$HELIOS_PORT" \
    --execution-rpc "$HELIOS_EXECUTION_RPC" \
    --consensus-rpc "$HELIOS_CONSENSUS_RPC" &
  PIDS+=("$!")
fi

if [ "$START_LLAMA" -eq 1 ]; then
  require_bin "llama-server" "Install with: brew install llama.cpp"
  if [ -z "$LLAMA_MODEL" ]; then
    echo "error: --llama requires --llama-model PATH" >&2
    exit 2
  fi
  if [ ! -f "$LLAMA_MODEL" ]; then
    echo "error: model file not found: $LLAMA_MODEL" >&2
    exit 2
  fi
  echo "Starting llama-server on http://${LOOPBACK_IP}:${LLAMA_PORT}..."
  if [ -n "$LLAMA_ALIAS" ]; then
    llama-server --host "$LOOPBACK_IP" --port "$LLAMA_PORT" --model "$LLAMA_MODEL" --alias "$LLAMA_ALIAS" &
  else
    llama-server --host "$LOOPBACK_IP" --port "$LLAMA_PORT" --model "$LLAMA_MODEL" &
  fi
  PIDS+=("$!")
fi

if [ "$START_OLLAMA" -eq 1 ]; then
  require_bin "ollama" "Install with: brew install ollama"
  if (exec 3<>"/dev/tcp/${LOOPBACK_IP}/${OLLAMA_PORT}") > /dev/null 2>&1; then
    echo "Ollama already answers on http://${LOOPBACK_IP}:${OLLAMA_PORT}; not starting another."
  else
    echo "Starting Ollama on http://${LOOPBACK_IP}:${OLLAMA_PORT}..."
    OLLAMA_HOST="${LOOPBACK_IP}:${OLLAMA_PORT}" ollama serve &
    PIDS+=("$!")
  fi
fi

if [ "$START_CLAUDE" -eq 1 ]; then
  require_bin "claude" "Install Claude Code from https://code.claude.com/docs/en/setup and sign in once by running: claude"
  require_bin "go" "The companion is built from this repository with Go (see docs/setup.md)."
  REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  COMPANION_DIR="$(mktemp -d "${TMPDIR:-/tmp}/accesslayer-claude-companion.XXXXXX")"
  TMP_DIRS+=("$COMPANION_DIR")
  echo "Building the Claude Code companion..."
  (cd "$REPO_ROOT" && go build -trimpath -o "$COMPANION_DIR/claude-companion" ./cmd/claude-companion)
  COMPANION_ARGS=()
  if [ "$START_TOR" -eq 1 ]; then
    COMPANION_ARGS+=(-https-proxy "http://${LOOPBACK_IP}:${TOR_HTTP_PORT}")
  else
    echo "note: without --tor, Claude Code connects to Anthropic directly and your IP address is visible to it."
  fi
  echo "Starting the Claude Code companion on http://${LOOPBACK_IP}:${CLAUDE_COMPANION_PORT}/v1..."
  "$COMPANION_DIR/claude-companion" "${COMPANION_ARGS[@]+"${COMPANION_ARGS[@]}"}" &
  PIDS+=("$!")
fi

if [ "$START_DETECTOR" -eq 1 ]; then
  if [ ! -x "$DETECTOR_PYTHON" ]; then
    echo "error: detector Python not found: $DETECTOR_PYTHON (see docs/reference/REDACTION-RESULTS.md)" >&2
    exit 2
  fi
  if [ ! -f "$DETECTOR_MODEL/model.safetensors" ]; then
    echo "error: detector model not found in $DETECTOR_MODEL" >&2
    exit 2
  fi
  if [ ! -e "$DETECTOR_TOKEN_FILE" ]; then
    token_dir="$(dirname "$DETECTOR_TOKEN_FILE")"
    mkdir -p "$token_dir"
    chmod 700 "$token_dir"
    # The token goes to a temporary file first, so a failed write leaves no empty token behind.
    # ln never replaces an existing name, so a token that another start put in place since the
    # check above is kept and used.
    token_tmp="$(mktemp "$token_dir/.pairing-token.XXXXXX")" || {
      echo "error: could not write a new pairing token to $DETECTOR_TOKEN_FILE" >&2
      exit 1
    }
    if ! "$DETECTOR_PYTHON" -I -c 'import secrets; print(secrets.token_hex(32))' > "$token_tmp" \
      || [ "$(wc -c < "$token_tmp")" -ne 65 ]; then
      rm -f "$token_tmp"
      echo "error: could not write a new pairing token to $DETECTOR_TOKEN_FILE" >&2
      exit 1
    fi
    if ln "$token_tmp" "$DETECTOR_TOKEN_FILE" 2> /dev/null; then
      echo "New pairing token written to $DETECTOR_TOKEN_FILE. In the app, open Settings, Privacy, click Pair, and paste it into the prompt."
    fi
    rm -f "$token_tmp"
  fi
  if ! "$DETECTOR_PYTHON" -I -c 'import os, sys; sys.exit(os.stat(sys.argv[1]).st_mode & 0o077 != 0)' "$DETECTOR_TOKEN_FILE"; then
    echo "error: $DETECTOR_TOKEN_FILE must not be readable by other users (chmod 600)" >&2
    exit 2
  fi
  echo "Starting privacy detector on http://${LOOPBACK_IP}:${DETECTOR_PORT}..."
  PYTHONDONTWRITEBYTECODE=1 "$DETECTOR_PYTHON" "$(dirname "$0")/detector/server.py" \
    --model "$DETECTOR_MODEL" --port "$DETECTOR_PORT" --key-fd 3 3<"$DETECTOR_TOKEN_FILE" &
  PIDS+=("$!")
fi

echo "Helpers running on ${LOOPBACK_IP}. Press Ctrl-C to stop."
wait
