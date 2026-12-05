#!/usr/bin/env bash
# Optional parts, from install to start. Run scripts/setup-core.sh first.
# With no options it sets up all of them. Everything binds to 127.0.0.1.
set -euo pipefail
cd "$(dirname "$0")/.."

SEARCH_PORT=8888
SEARXNG_DIR="$HOME/.config/searxng"
LLAMA_MODEL="$HOME/models/Qwen3-4B-Instruct-2507-Q4_K_M.gguf"
DETECTOR_VENV="$HOME/.local/share/accesslayer-detector/venv"
DETECTOR_MODEL="$HOME/models/redefiner-0.8b"

usage() {
  cat <<'EOF'
Usage: scripts/setup-optional.sh [--search] [--llama] [--detector] [--claude]

  --search    SearXNG in a container (colima + docker) on http://127.0.0.1:8888, kept running
  --llama     llama.cpp and the pinned Qwen3-4B-Instruct-2507 GGUF, served on 127.0.0.1:8080
  --detector  Your own privacy detector (Python 3.12 venv and the pinned model)
  --claude    The Claude Code companion on 127.0.0.1:42874 (needs a signed-in `claude`)

No option means all four. --llama, --detector and --claude then run in this terminal
through scripts/start-helpers.sh; Ctrl-C stops them. SearXNG keeps running.
EOF
}

search=0 llama=0 detector=0 claude=0
for arg in "$@"; do
  case "$arg" in
    --search) search=1 ;;
    --llama) llama=1 ;;
    --detector) detector=1 ;;
    --claude) claude=1 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
[ "$#" -gt 0 ] || search=1 llama=1 detector=1 claude=1

step() { printf '\n==> %s\n' "$*"; }
die() { echo "setup-optional: $*" >&2; exit 1; }
need() { command -v "$1" > /dev/null 2>&1 || brew install "${2:-$1}"; }

command -v brew > /dev/null 2>&1 || die "run scripts/setup-core.sh first"
eval "$(/opt/homebrew/bin/brew shellenv)"
helpers=()
notes=()

if [ "$search" = 1 ]; then
  step "Web search: SearXNG on 127.0.0.1:$SEARCH_PORT"
  need docker
  if ! docker info > /dev/null 2>&1; then
    need colima
    colima start
  fi
  mkdir -p "$SEARXNG_DIR"
  # The app asks for format=json, which SearXNG turns off unless settings allow it.
  [ -f "$SEARXNG_DIR/settings.yml" ] || printf 'use_default_settings: true\nserver:\n  secret_key: "%s"\n  limiter: false\nsearch:\n  formats: [html, json]\n' \
    "$(openssl rand -hex 32)" > "$SEARXNG_DIR/settings.yml"
  if docker container inspect searxng > /dev/null 2>&1; then
    docker start searxng > /dev/null
  else
    docker run -d --name searxng --restart unless-stopped -p "127.0.0.1:$SEARCH_PORT:8080" \
      -v "$SEARXNG_DIR:/etc/searxng" searxng/searxng > /dev/null
  fi
  for _ in $(seq 1 60); do
    curl -fsS "http://127.0.0.1:$SEARCH_PORT/search?q=ethereum&format=json" > /dev/null 2>&1 && break
    sleep 1
  done
  curl -fsS "http://127.0.0.1:$SEARCH_PORT/search?q=ethereum&format=json" > /dev/null || die "SearXNG did not answer; see: docker logs searxng"
  notes+=("Web search: Settings > Advanced > Web search > Search address http://127.0.0.1:$SEARCH_PORT, Save.")
fi

if [ "$llama" = 1 ]; then
  step "llama-server and the pinned Qwen3-4B model"
  need llama-server llama.cpp
  need uv
  # Pinned revision from docs/setup.md B5.
  [ -f "$LLAMA_MODEL" ] || uvx --from huggingface-hub hf download unsloth/Qwen3-4B-Instruct-2507-GGUF \
    Qwen3-4B-Instruct-2507-Q4_K_M.gguf --revision a06e946bb6b655725eafa393f4a9745d460374c9 --local-dir "$HOME/models"
  helpers+=(--llama --llama-model "$LLAMA_MODEL")
  notes+=("llama-server: Assistant > llama-server, Base URL http://127.0.0.1:8080/v1, Check connection, pick the model (the test prompt is sent by itself).")
fi

if [ "$detector" = 1 ]; then
  step "Own privacy detector"
  need uv
  [ -x "$DETECTOR_VENV/bin/python" ] || uv venv --python 3.12 "$DETECTOR_VENV"
  VIRTUAL_ENV="$DETECTOR_VENV" uv pip install --require-hashes -r scripts/detector/requirements.txt
  # Pinned revision and file list from docs/setup.md B6; the detector refuses any other file.
  [ -f "$DETECTOR_MODEL/model.safetensors" ] || "$DETECTOR_VENV/bin/hf" download jungroo-ai/redefiner-0.8b \
    --revision 54c7b831c1020ba1a6712f31dec8ff5ded7ee607 \
    --include LICENSE --include NOTICE --include chat_template.jinja --include config.json --include merges.txt \
    --include model.safetensors --include tokenizer.json --include tokenizer_config.json --include vocab.json \
    --local-dir "$DETECTOR_MODEL"
  helpers+=(--detector)
  notes+=("Detector: Settings > Advanced > privacy detector > My own, then Settings > Privacy > Pair with ~/.local/state/accesslayer-detector/pairing-token.")
fi

if [ "$claude" = 1 ]; then
  step "Claude Code companion"
  command -v claude > /dev/null 2>&1 || brew install --cask claude-code
  helpers+=(--claude)
  notes+=("Claude companion: run 'claude' once to sign in if you have not; then pick the Claude Code provider in the app.")
fi

echo
echo "Optional parts ready. In the app:"
for n in "${notes[@]}"; do echo "  - $n"; done

if [ "${#helpers[@]}" -gt 0 ]; then
  step "Starting helpers (Ctrl-C stops them)"
  exec bash scripts/start-helpers.sh "${helpers[@]}"
fi
