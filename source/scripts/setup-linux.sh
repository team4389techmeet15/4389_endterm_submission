#!/usr/bin/env bash
# Sets up the local services that Verity uses on Linux (Proposal DA-78), after
# scripts/build-linux.sh has installed the app.
#
# It downloads each program at a pinned version and checks its SHA-256
# (scripts/linux/helpers.lock), runs every chosen service as a systemd user service bound to
# 127.0.0.1 (so they start again at each login), and writes ~/.config/verity/setup.json.
# The next time you start verity, it asks once and then connects to these services.
#
#   ./scripts/setup-linux.sh                  local test chain (Anvil) and privacy detector
#   ./scripts/setup-linux.sh --all            also the simulator, Tor, SearXNG and Claude companion
#   ./scripts/setup-linux.sh --status         show which services run
#   ./scripts/setup-linux.sh --stop           stop and disable every service
#
# Services (Anvil and the detector are on unless you pass --no-anvil or --no-detector):
#   --sim                 payment simulator: a second Anvil on 127.0.0.1:8547
#   --tor                 Tor SOCKS on 127.0.0.1:9050 (and HTTP tunnel 9080 with --claude)
#   --searxng             SearXNG web search on 127.0.0.1:8888 (needs Docker or Podman)
#   --claude              Claude Code companion on 127.0.0.1:42874 (needs a signed-in claude CLI)
#   --helios URL          Helios on 127.0.0.1:8546 for Sepolia; URL is your Sepolia execution RPC
#   --llama MODEL.gguf    your installed llama-server on 127.0.0.1:8080 with this model
#   --all                 --sim --tor --searxng --claude (Helios and llama need their inputs)
#   --no-anvil, --no-detector
#
# Other options:
#   --no-start            install and write the setup file, but do not start anything
#   --check               report what is missing and change nothing
#   -h, --help
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
lock="$repo_root/scripts/linux/helpers.lock"

data_home="${XDG_DATA_HOME:-$HOME/.local/share}"
state_home="${XDG_STATE_HOME:-$HOME/.local/state}"
config_home="${XDG_CONFIG_HOME:-$HOME/.config}"
cache_home="${XDG_CACHE_HOME:-$HOME/.cache}"

helpers_dir="$data_home/verity-helpers"
helpers_state="$state_home/verity-helpers"
cache_dir="$cache_home/verity-helpers"
unit_dir="$config_home/systemd/user"
setup_file="$config_home/verity/setup.json"
# These three match the defaults of scripts/start-helpers.sh, so both scripts share them.
detector_dir="$data_home/accesslayer-detector"
detector_token="$state_home/accesslayer-detector/pairing-token"
detector_model="$HOME/models/redefiner-0.8b"

ip=127.0.0.1
anvil_port=8545
sim_port=8547
helios_port=8546
tor_port=9050
tor_http_port=9080
searxng_port=8888
llama_port=8080
detector_port=42873
companion_port=42874
all_units=(verity-anvil verity-sim verity-detector verity-tor verity-helios verity-searxng verity-claude verity-llama)

want_anvil=1; want_detector=1; want_sim=0; want_tor=0; want_searxng=0; want_claude=0
helios_rpc=""; llama_model=""
mode=setup; no_start=0

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }
ok() { printf '  ok       %s\n' "$*"; }
warn() { printf '  warning  %s\n' "$*"; }

while [ "$#" -gt 0 ]; do
  case "$1" in
    --sim) want_sim=1 ;;
    --tor) want_tor=1 ;;
    --searxng) want_searxng=1 ;;
    --claude) want_claude=1 ;;
    --helios) [ "$#" -ge 2 ] || die "--helios needs your Sepolia execution RPC URL"; helios_rpc="$2"; shift ;;
    --llama) [ "$#" -ge 2 ] || die "--llama needs the path of a .gguf model"; llama_model="$2"; shift ;;
    --all) want_sim=1; want_tor=1; want_searxng=1; want_claude=1 ;;
    --no-anvil) want_anvil=0 ;;
    --no-detector) want_detector=0 ;;
    --no-start) no_start=1 ;;
    --check) mode=check ;;
    --status) mode=status ;;
    --stop) mode=stop ;;
    -h|--help) sed -n '2,31p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "unknown option: $1 (try --help)" ;;
  esac
  shift
done

[ "$(uname -s)" = Linux ] || die "this script is for Linux"
case "$(uname -m)" in
  x86_64) arch=x86_64 ;;
  aarch64|arm64) arch=aarch64 ;;
  *) die "unsupported architecture $(uname -m)" ;;
esac

port_open() { (exec 3<>"/dev/tcp/$ip/$1") >/dev/null 2>&1; }

unit_state() { systemctl --user is-active "$1.service" 2>/dev/null || true; }

show_status() {
  printf '%-18s %-10s %s\n' SERVICE STATE ADDRESS
  local u port
  for u in "${all_units[@]}"; do
    case "$u" in
      verity-anvil) port=$anvil_port ;; verity-sim) port=$sim_port ;;
      verity-detector) port=$detector_port ;; verity-tor) port=$tor_port ;;
      verity-helios) port=$helios_port ;; verity-searxng) port=$searxng_port ;;
      verity-claude) port=$companion_port ;; verity-llama) port=$llama_port ;;
    esac
    [ -f "$unit_dir/$u.service" ] || continue
    local st; st="$(unit_state "$u")"
    if [ "$st" = active ] && ! port_open "$port"; then st="starting"; fi
    printf '%-18s %-10s %s\n' "${u#verity-}" "$st" "$ip:$port"
  done
  [ -f "$setup_file" ] && echo "Setup file: $setup_file"
  return 0
}

if [ "$mode" = status ]; then show_status; exit 0; fi

if [ "$mode" = stop ]; then
  for u in "${all_units[@]}"; do
    [ -f "$unit_dir/$u.service" ] && systemctl --user disable --now "$u.service" 2>/dev/null || true
  done
  echo "Stopped and disabled every Verity service. Downloads and data are kept in $helpers_dir and $helpers_state."
  exit 0
fi

# ---------------------------------------------------------------------------
step "Checks"
problems=()
for tool in curl tar gzip sha256sum systemctl; do
  command -v "$tool" >/dev/null && ok "$tool" || problems+=("$tool is not installed")
done
if systemctl --user show-environment >/dev/null 2>&1; then ok "systemd user session"
else problems+=("no systemd user session (systemctl --user does not answer)"); fi
command -v verity >/dev/null && ok "verity is installed" || warn "verity is not on PATH; run ./scripts/build-linux.sh first"
if [ "$want_detector" = 1 ] && [ "$arch" != x86_64 ]; then
  problems+=("the detector lock (scripts/detector/requirements-linux.txt) covers x86_64 only; pass --no-detector")
fi
container=""
if [ "$want_searxng" = 1 ]; then
  for c in docker podman; do
    if command -v "$c" >/dev/null && "$c" info >/dev/null 2>&1; then container="$c"; break; fi
  done
  if [ -n "$container" ]; then ok "$container for SearXNG"
  elif command -v docker >/dev/null; then problems+=("docker does not answer for this user; add yourself to the docker group (sudo usermod -aG docker \$USER), then log in again")
  else problems+=("SearXNG needs Docker or Podman; install one, or leave out --searxng"); fi
fi
if [ "$want_claude" = 1 ]; then
  command -v claude >/dev/null && ok "claude CLI" || problems+=("--claude needs the claude CLI; install it and sign in once by running: claude")
  command -v go >/dev/null && ok "go (builds the companion)" || problems+=("--claude needs Go to build cmd/claude-companion")
fi
if [ -n "$llama_model" ]; then
  command -v llama-server >/dev/null && ok "llama-server" || problems+=("--llama needs llama-server on PATH (llama.cpp)")
  [ -f "$llama_model" ] || problems+=("model file not found: $llama_model")
fi
if [ -n "$helios_rpc" ]; then
  case "$helios_rpc" in https://*) ok "Helios execution RPC" ;; *) problems+=("--helios needs an https:// Sepolia RPC URL") ;; esac
fi
for pair in "anvil:$want_anvil:$anvil_port" "sim:$want_sim:$sim_port" "detector:$want_detector:$detector_port" \
            "tor:$want_tor:$tor_port" "searxng:$want_searxng:$searxng_port" "claude:$want_claude:$companion_port"; do
  IFS=: read -r name on port <<<"$pair"
  if [ "$on" = 1 ] && port_open "$port" && [ "$(unit_state "verity-$name")" != active ]; then
    problems+=("port $port for $name is taken by another program; stop it first")
  fi
done
if [ "$mode" = check ]; then
  for p in "${problems[@]+"${problems[@]}"}"; do echo "  problem  $p"; done
  [ "${#problems[@]}" -eq 0 ] && echo "Ready." || echo "Not ready."
  exit 0
fi
if [ "${#problems[@]}" -gt 0 ]; then
  for p in "${problems[@]}"; do echo "ERROR: $p" >&2; done
  exit 1
fi

mkdir -p "$helpers_dir/bin" "$helpers_state" "$cache_dir" "$unit_dir" "$(dirname "$setup_file")"
chmod 700 "$helpers_state"

# fetch NAME: prints the path of the checked download of lock row NAME-<arch> or NAME.
fetch() {
  local row name url sum file
  row="$(awk -F '\t' -v a="$1-$arch" -v b="$1" '$1==a || $1==b {print; exit}' "$lock")"
  [ -n "$row" ] || die "no row for $1 in $lock"
  IFS=$'\t' read -r name _ url sum _ <<<"$row"
  file="$cache_dir/$(basename "${url//%2B/+}")"
  if [ ! -f "$file" ] || [ "$(sha256sum "$file" | cut -c1-64)" != "$sum" ]; then
    echo "  download $name" >&2
    curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$file.part" "$url" >&2
    mv "$file.part" "$file"
  fi
  [ "$(sha256sum "$file" | cut -c1-64)" = "$sum" ] || { rm -f "$file"; die "$name failed its SHA-256 check"; }
  printf '%s\n' "$file"
}

# unpack NAME DIR: unpacks the download into DIR once per pinned file.
unpack() {
  local file; file="$(fetch "$1")"
  local stamp="$2/.verity-sha256"
  if [ -f "$stamp" ] && [ "$(cat "$stamp")" = "$(sha256sum "$file" | cut -c1-64)" ]; then return; fi
  rm -rf "$2"; mkdir -p "$2"
  tar -xzf "$file" -C "$2"
  sha256sum "$file" | cut -c1-64 > "$stamp"
}

# Quote one systemd value without expanding path specifiers.
unit_quote() {
  local value="$1"
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//%/%%}"
  value="${value//$'\n'/\\n}"
  value="${value//$'\r'/\\r}"
  value="${value//$'\t'/\\t}"
  printf '"%s"' "$value"
}

# Serialize command arguments while preserving literal dollar signs.
unit_command() {
  local arg separator=""
  for arg in "$@"; do
    printf '%s' "$separator"
    unit_quote "${arg//\$/\$\$}"
    separator=" "
  done
}

# write_unit NAME DESCRIPTION EXEC [EXTRA]: one systemd user service.
write_unit() {
  cat > "$unit_dir/$1.service" <<EOF
[Unit]
Description=$2 for Verity (scripts/setup-linux.sh)

[Service]
ExecStart=$3
Restart=on-failure
RestartSec=5
${4:-}

[Install]
WantedBy=default.target
EOF
}

chosen=()

# ---------------------------------------------------------------------------
if [ "$want_anvil" = 1 ] || [ "$want_sim" = 1 ]; then
  step "Anvil (Foundry v1.10.0)"
  # Use an anvil that is already installed (on PATH or from foundryup) when it is the pinned
  # version; download the pinned archive only otherwise.
  pinned="$(awk -F '\t' -v a="foundry-$arch" '$1==a {sub(/^v/, "", $2); print $2; exit}' "$lock")"
  anvil_bin=""
  for cand in "$(command -v anvil 2>/dev/null || true)" "${FOUNDRY_DIR:-$HOME/.foundry}/bin/anvil"; do
    [ -n "$cand" ] && [ -x "$cand" ] || continue
    have="$("$cand" --version 2>/dev/null | sed -n 's/^anvil Version: \([0-9.]*\).*/\1/p' | head -1)"
    if [ "$have" = "$pinned" ]; then anvil_bin="$(realpath "$cand")"; break; fi
    warn "$cand is anvil ${have:-of an unknown version}, not the pinned $pinned; using the pinned download"
  done
  if [ -n "$anvil_bin" ]; then
    ok "using your installed $anvil_bin"
  else
    unpack foundry "$helpers_dir/foundry"
    anvil_bin="$helpers_dir/foundry/anvil"
    [ -x "$anvil_bin" ] || die "the Foundry archive holds no anvil"
  fi
  ok "$("$anvil_bin" --version | head -1)"
  if [ "$want_anvil" = 1 ]; then
    write_unit verity-anvil "Local test chain (Anvil, chain 31337)" \
      "$(unit_command "$anvil_bin" --host "$ip" --port "$anvil_port" --chain-id 31337 --state "$helpers_state/anvil-state.json" --state-interval 30)"
    chosen+=(verity-anvil)
  fi
  if [ "$want_sim" = 1 ]; then
    # No chain ID: Verity resets this node to a Sepolia fork for each check.
    write_unit verity-sim "Payment simulator (Anvil)" "$(unit_command "$anvil_bin" --host "$ip" --port "$sim_port")"
    chosen+=(verity-sim)
  fi
fi

# ---------------------------------------------------------------------------
if [ "$want_detector" = 1 ]; then
  step "Privacy detector (redefiner-0.8b)"
  venv="$detector_dir/venv"
  req="$repo_root/scripts/detector/requirements-linux.txt"
  req_sum="$(sha256sum "$req" | cut -c1-64)"

  # make_venv PYTHON: a fresh venv with the locked packages. Fails without leaving a stamp.
  make_venv() {
    rm -rf "$venv"
    "$1" -m venv "$venv" &&
    "$venv/bin/python" -m pip install --quiet --disable-pip-version-check --no-input \
      --require-hashes --only-binary :all: --no-deps \
      --index-url https://pypi.org/simple --extra-index-url https://download.pytorch.org/whl/cpu \
      -r "$req"
  }

  # Use a system Python 3.12 or newer that has venv and ensurepip, the oldest first, because
  # the detector's results were measured with 3.12. Download the pinned 3.12.16 otherwise.
  py=""
  for cand in python3.12 python3.13 python3.14 python3.15 python3.16 python3; do
    c="$(command -v "$cand" 2>/dev/null)" || continue
    "$c" -I -c 'import sys, venv, ensurepip; sys.exit(sys.version_info < (3, 12))' 2>/dev/null || continue
    py="$(realpath "$c")"; break
  done
  stamp_for() { printf '%s %s\n' "$req_sum" "$("$1" -I -c 'import sys; print(sys.version.split()[0])')"; }
  fetch_python() {
    unpack python "$helpers_dir/python"
    py="$helpers_dir/python/python/bin/python3"
    [ -x "$py" ] || die "the Python archive holds no python3"
  }
  if [ -n "$py" ]; then ok "using your system $py ($("$py" --version))"; else fetch_python; ok "pinned $("$py" --version)"; fi
  case "$("$py" -I -c 'import sys; print(sys.version_info[:2] == (3, 12))')" in
    True) ;;
    *) warn "the detector's results were measured with Python 3.12; $("$py" --version) may give different results" ;;
  esac

  if [ ! -f "$venv/.verity-requirements" ] || [ "$(cat "$venv/.verity-requirements")" != "$(stamp_for "$py")" ]; then
    echo "  installing the detector's Python packages (about 1 GB)"
    if ! make_venv "$py"; then
      case "$py" in
        "$helpers_dir"/*) die "the detector's Python packages did not install" ;;
      esac
      warn "the packages did not install with $py; trying the pinned Python 3.12.16"
      fetch_python
      make_venv "$py" || die "the detector's Python packages did not install"
    fi
    stamp_for "$py" > "$venv/.verity-requirements"
  fi
  ok "Python packages match requirements-linux.txt"

  # The server reads policy.txt and model-manifest.json next to itself.
  mkdir -p "$detector_dir/server"
  cp "$repo_root/scripts/detector/server.py" "$repo_root/scripts/detector/policy.txt" \
    "$repo_root/scripts/detector/model-manifest.json" "$detector_dir/server/"

  # Download each file of the manifest at its pinned revision and check its SHA-256.
  mkdir -p "$detector_model"
  "$venv/bin/python" -I - "$repo_root/scripts/detector/model-manifest.json" "$detector_model" <<'PY'
import hashlib, json, os, sys, urllib.request
manifest = json.load(open(sys.argv[1]))
out = sys.argv[2]
for name, want in manifest["files"].items():
    path = os.path.join(out, name)
    def digest():
        h = hashlib.sha256()
        with open(path, "rb") as f:
            for chunk in iter(lambda: f.read(1 << 20), b""):
                h.update(chunk)
        return h.hexdigest()
    if os.path.exists(path) and digest() == want:
        continue
    url = f"https://huggingface.co/{manifest['model']}/resolve/{manifest['revision']}/{name}"
    print(f"  download {name}", flush=True)
    with urllib.request.urlopen(url) as r, open(path + ".part", "wb") as f:
        while chunk := r.read(1 << 20):
            f.write(chunk)
    os.replace(path + ".part", path)
    if digest() != want:
        os.remove(path)
        sys.exit(f"ERROR: {name} failed its SHA-256 check")
extra = set(os.listdir(out)) - set(manifest["files"])
if extra:
    sys.exit(f"ERROR: {out} holds files that the manifest does not list: {sorted(extra)}")
PY
  ok "model files match model-manifest.json"

  token_dir="$(dirname "$detector_token")"
  mkdir -p "$token_dir"; chmod 700 "$token_dir"
  if [ ! -s "$detector_token" ]; then
    (umask 077; "$venv/bin/python" -I -c 'import secrets; print(secrets.token_hex(32))' > "$detector_token")
    ok "new pairing token in $detector_token"
  fi
  chmod 600 "$detector_token"

  cat > "$helpers_dir/bin/verity-detector" <<EOF
#!/bin/sh
# Started by verity-detector.service. The key goes to the server on file descriptor 3.
export PYTHONDONTWRITEBYTECODE=1
exec "$venv/bin/python" -I "$detector_dir/server/server.py" --model "$detector_model" --port $detector_port --device cpu --key-fd 3 3<"$detector_token"
EOF
  chmod 755 "$helpers_dir/bin/verity-detector"
  write_unit verity-detector "Privacy detector" "$(unit_command "$helpers_dir/bin/verity-detector")"
  chosen+=(verity-detector)
fi

# ---------------------------------------------------------------------------
if [ "$want_tor" = 1 ]; then
  step "Tor (Expert Bundle 16.0.3)"
  unpack tor "$helpers_dir/tor"
  tor_bin="$helpers_dir/tor/tor/tor"
  [ -x "$tor_bin" ] || die "the Tor archive holds no tor/tor"
  mkdir -p "$helpers_state/tor"; chmod 700 "$helpers_state/tor"
  {
    echo "SocksPort $ip:$tor_port IsolateSOCKSAuth"
    [ "$want_claude" = 1 ] && echo "HTTPTunnelPort $ip:$tor_http_port"
    printf 'DataDirectory "%s"\n' "$helpers_state/tor"
    echo "ClientOnly 1"
    echo "AvoidDiskWrites 1"
    printf 'GeoIPFile "%s"\n' "$helpers_dir/tor/data/geoip"
    printf 'GeoIPv6File "%s"\n' "$helpers_dir/tor/data/geoip6"
  } > "$helpers_dir/torrc"
  : > "$helpers_dir/torrc.defaults"
  write_unit verity-tor "Tor" "$(unit_command "$tor_bin" -f "$helpers_dir/torrc" --defaults-torrc "$helpers_dir/torrc.defaults")" \
    "Environment=$(unit_quote "LD_LIBRARY_PATH=$helpers_dir/tor/tor")"
  ok "$(LD_LIBRARY_PATH="$helpers_dir/tor/tor" "$tor_bin" --version | head -1)"
  chosen+=(verity-tor)
fi

# ---------------------------------------------------------------------------
if [ -n "$helios_rpc" ]; then
  step "Helios 0.12.1 (Sepolia)"
  unpack helios "$helpers_dir/helios"
  helios_bin="$helpers_dir/helios/helios"
  [ -x "$helios_bin" ] || die "the Helios archive holds no helios"
  # The RPC URL can hold an API key, so it lives in a file only you can read.
  (umask 077; printf 'HELIOS_EXECUTION_RPC=%s\n' "$helios_rpc" > "$helpers_state/helios.env")
  write_unit verity-helios "Helios light client (Sepolia)" \
    "$(unit_command "$helios_bin" ethereum --network sepolia --rpc-bind-ip "$ip" --rpc-port "$helios_port" --execution-rpc) \${HELIOS_EXECUTION_RPC} $(unit_command --consensus-rpc https://www.lightclientdata.org)" \
    "EnvironmentFile=$(unit_quote "$helpers_state/helios.env")"
  chosen+=(verity-helios)
fi

# ---------------------------------------------------------------------------
if [ "$want_searxng" = 1 ]; then
  step "SearXNG ($container)"
  row="$(awk -F '\t' '$1=="searxng"{print; exit}' "$lock")"
  IFS=$'\t' read -r _ _ image digest _ <<<"$row"
  ref="${image%%:*}@sha256:$digest"
  "$container" pull --quiet "$ref" >/dev/null
  ok "$ref"
  conf="$config_home/verity/searxng"
  mkdir -p "$conf"
  if [ ! -f "$conf/settings.yml" ]; then
    secret="$(head -c 32 /dev/urandom | sha256sum | cut -c1-64)"
    (umask 077; cat > "$conf/settings.yml" <<EOF
# Written by scripts/setup-linux.sh. Verity reads JSON results, so the json format is on.
use_default_settings: true
server:
  secret_key: "$secret"
  limiter: false
  image_proxy: false
search:
  formats:
    - html
    - json
EOF
    )
  fi
  write_unit verity-searxng "SearXNG web search" \
    "$(unit_command "$(command -v "$container")" run --rm --name verity-searxng -p "$ip:$searxng_port:8080" -v "$conf:/etc/searxng:Z" "$ref")" \
    "ExecStartPre=-$(unit_command "$(command -v "$container")" rm -f verity-searxng)
ExecStop=$(unit_command "$(command -v "$container")" stop verity-searxng)"
  chosen+=(verity-searxng)
fi

# ---------------------------------------------------------------------------
if [ "$want_claude" = 1 ]; then
  step "Claude Code companion"
  (cd "$repo_root" && CGO_ENABLED=0 go build -trimpath -o "$helpers_dir/bin/claude-companion" ./cmd/claude-companion)
  args=("$helpers_dir/bin/claude-companion")
  [ "$want_tor" = 1 ] && args+=(-https-proxy "http://$ip:$tor_http_port")
  write_unit verity-claude "Claude Code companion" "$(unit_command "${args[@]}")" \
    "Environment=$(unit_quote "PATH=$(dirname "$(command -v claude)"):/usr/bin:/bin")"
  ok "built $helpers_dir/bin/claude-companion"
  chosen+=(verity-claude)
fi

# ---------------------------------------------------------------------------
if [ -n "$llama_model" ]; then
  step "llama-server"
  write_unit verity-llama "Local model (llama-server)" \
    "$(unit_command "$(command -v llama-server)" --host "$ip" --port "$llama_port" --model "$(realpath "$llama_model")")"
  chosen+=(verity-llama)
fi

# ---------------------------------------------------------------------------
step "Setup file for verity"
{
  printf '{\n  "version": 1'
  if [ -n "$helios_rpc" ]; then
    printf ',\n  "network": {"rpcUrl": "http://%s:%s", "chainId": 11155111, "label": "Sepolia through Helios on this computer"},\n  "helios": true' "$ip" "$helios_port"
  elif [ "$want_anvil" = 1 ]; then
    printf ',\n  "network": {"rpcUrl": "http://%s:%s", "chainId": 31337, "label": "Anvil on this computer"}' "$ip" "$anvil_port"
  fi
  [ "$want_sim" = 1 ] && printf ',\n  "simulator": "http://%s:%s"' "$ip" "$sim_port"
  [ "$want_tor" = 1 ] && printf ',\n  "tor": "%s:%s"' "$ip" "$tor_port"
  [ "$want_detector" = 1 ] && printf ',\n  "detector": {"port": %s, "tokenFile": "%s"}' "$detector_port" "$detector_token"
  [ "$want_searxng" = 1 ] && printf ',\n  "searchUrl": "http://%s:%s"' "$ip" "$searxng_port"
  printf '\n}\n'
} > "$setup_file.part"
chmod 600 "$setup_file.part"
mv "$setup_file.part" "$setup_file"
ok "$setup_file"

# ---------------------------------------------------------------------------
step "Services"
systemctl --user daemon-reload
for u in "${all_units[@]}"; do
  if [[ " ${chosen[*]-} " != *" $u "* ]] && [ -f "$unit_dir/$u.service" ]; then
    systemctl --user disable --now "$u.service" 2>/dev/null || true
    echo "  stopped  ${u#verity-} (not chosen this time)"
  fi
done
if [ "$no_start" = 1 ]; then
  echo "  not started (--no-start). Start them with: systemctl --user enable --now ${chosen[*]/%/.service}"
else
  for u in "${chosen[@]}"; do
    systemctl --user enable "$u.service" >/dev/null 2>&1
    systemctl --user restart "$u.service"
  done
  # The detector loads its model first, which takes a while on a CPU.
  for _ in $(seq 1 90); do
    waiting=0
    for u in "${chosen[@]}"; do
      case "$u" in
        verity-anvil) port_open $anvil_port || waiting=1 ;; verity-sim) port_open $sim_port || waiting=1 ;;
        verity-detector) port_open $detector_port || waiting=1 ;; verity-tor) port_open $tor_port || waiting=1 ;;
        verity-searxng) port_open $searxng_port || waiting=1 ;; verity-claude) port_open $companion_port || waiting=1 ;;
      esac
    done
    [ "$waiting" = 0 ] && break
    sleep 2
  done
  show_status
  for u in "${chosen[@]}"; do
    if [ "$(unit_state "$u")" != active ]; then
      warn "${u#verity-} is not running; see: journalctl --user -u $u.service"
    fi
  done
fi

cat <<EOF

Next steps
  1. Start verity. It asks once whether to use these services; choose "Use them".
EOF
if [ "$want_anvil" = 1 ]; then cat <<EOF
  2. In MetaMask, add the network http://$ip:$anvil_port with chain ID 31337, and import an
     Anvil test account. After a chain reset, clear MetaMask's activity and nonce data.
EOF
fi
if [ "$want_claude" = 1 ]; then cat <<EOF
  -  Add the Claude Code companion as a model in verity (address http://$ip:$companion_port/v1).
     Its key: $helpers_dir/bin/claude-companion -show-key
EOF
fi
if [ -n "$llama_model" ]; then cat <<EOF
  -  Add the local model in verity (address http://$ip:$llama_port/v1).
EOF
fi
cat <<EOF
  -  Status: ./scripts/setup-linux.sh --status     Stop everything: ./scripts/setup-linux.sh --stop
EOF
