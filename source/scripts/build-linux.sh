#!/usr/bin/env bash
# Builds and installs Verity for Linux in one step (DA-02, DA-18): checks the machine, installs
# missing build packages, downloads the Go and JavaScript dependencies, builds the frontend and
# the 'verity' binary, packs build/verity-<version>-linux-<arch>.tar.gz, and installs it for
# this user (~/.local, no root).
#
#   ./scripts/build-linux.sh              check, install missing packages, build, package, install
#   ./scripts/build-linux.sh --check      report what is missing and change nothing
#   ./scripts/build-linux.sh --test       also run the Go tests and the frontend unit tests
#   ./scripts/build-linux.sh --no-install build and package only; do not install
#   ./scripts/build-linux.sh --no-sudo    never install system packages; stop if one is missing
#
# Environment: VERSION (default 0.1.0), OUT_DIR (default build/), GO_TAGS (extra Go build
# tags; 'dev' is refused), SKIP_FRONTEND=1 (reuse frontend/dist).
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

check_only=0; run_tests=0; do_install=1; use_sudo=1
for arg in "$@"; do
  case "$arg" in
    --check) check_only=1 ;;
    --test) run_tests=1 ;;
    --install) do_install=1 ;;   # the default; kept so older commands still work
    --no-install) do_install=0 ;;
    --no-sudo) use_sudo=0 ;;
    -h|--help) sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "Unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

out_dir="${OUT_DIR:-$repo_root/build}"
version="${VERSION:-0.1.0}"
go_tags="${GO_TAGS:-}"
skip_frontend="${SKIP_FRONTEND:-0}"
bin_name="verity"

step() { printf '\n== %s\n' "$*"; }
ok() { printf '  ok       %s\n' "$*"; }
warn() { printf '  warning  %s\n' "$*"; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

# version_ge A B: true when version A >= version B (dotted numbers).
version_ge() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]; }

# ---------------------------------------------------------------------------
step "Platform"
[ "$(uname -s)" = "Linux" ] || fail "this script builds the Linux app. On macOS use scripts/build-macos-app.sh."
arch="$(uname -m)"
case "$arch" in
  x86_64) goarch=amd64 ;;
  aarch64|arm64) goarch=arm64; arch=aarch64 ;;
  *) fail "unsupported architecture $arch" ;;
esac
ok "Linux $arch"

# A dev build disables script-world isolation and allows localhost, and a devserver build opens a
# loopback HTTP server, so neither is ever packaged.
normalized_tags="$(printf '%s' "$go_tags" | tr ' ,' ',,')"
case ",$normalized_tags," in
  *,dev,*|*,devserver,*) fail "refusing to package a build with GO_TAGS containing 'dev' or 'devserver' ($go_tags)" ;;
esac

# ---------------------------------------------------------------------------
step "System packages"
if command -v apt-get >/dev/null; then
  mgr=apt
  pkgs=(build-essential pkg-config nodejs npm libgtk-3-dev libwebkit2gtk-4.1-dev libsecret-1-dev)
  have_pkg() { dpkg -s "$1" >/dev/null 2>&1; }
  install_cmd=(sudo apt-get install -y)
elif command -v dnf >/dev/null; then
  mgr=dnf
  pkgs=(gcc make pkgconf-pkg-config nodejs npm gtk3-devel webkit2gtk4.1-devel libsecret-devel)
  have_pkg() { rpm -q "$1" >/dev/null 2>&1; }
  install_cmd=(sudo dnf install -y)
else
  mgr=none
  pkgs=()
  warn "no apt or dnf; install a C compiler, pkg-config, Node.js and npm, and the dev packages for GTK 3, WebKitGTK 4.1 and libsecret by hand"
fi
missing_pkgs=()
for p in "${pkgs[@]+"${pkgs[@]}"}"; do
  if have_pkg "$p"; then ok "$p"; else printf '  missing  %s\n' "$p"; missing_pkgs+=("$p"); fi
done

# ---------------------------------------------------------------------------
step "Tools"
problems=()
go_min="$(sed -n 's/^go \([0-9.]*\)$/\1/p' go.mod)"
if command -v go >/dev/null; then
  go_have="$(go env GOVERSION | sed 's/^go//')"
  if version_ge "$go_have" "$go_min"; then ok "go $go_have (go.mod needs $go_min)"
  else problems+=("Go $go_have is older than $go_min from go.mod; install a newer Go from https://go.dev/dl/"); printf '  old      go %s (need %s)\n' "$go_have" "$go_min"; fi
else
  problems+=("Go is not installed; install Go $go_min or newer from https://go.dev/dl/")
  printf '  missing  go\n'
fi
node_min=18
if command -v node >/dev/null; then
  node_have="$(node --version | sed 's/^v//')"
  if version_ge "$node_have" "$node_min"; then ok "node $node_have"
  else problems+=("Node.js $node_have is older than $node_min (needed by Vite)"); printf '  old      node %s (need %s)\n' "$node_have" "$node_min"; fi
elif [ "$mgr" = none ]; then
  problems+=("Node.js is not installed")
fi

# ---------------------------------------------------------------------------
step "Bundled document reader"
glp="internal/third_party/goliteparse"
if [ -f "$glp/go.mod" ] && grep -q "=> ./$glp" go.mod; then
  ok "$glp (go.mod replace line present)"
  if (cd "$glp" && [ "$(sha256sum models/ocria-nano-latin.bin | cut -c1-64)" = "$(tr -d '[:space:]' < models/ocria-nano-latin.bin.sha256)" ] \
      && [ "$(gzip -dc wasm/goliteparse.wasm.gz | sha256sum | cut -c1-64)" = "$(tr -d '[:space:]' < wasm/goliteparse.wasm.sha256)" ]); then
    ok "wasm and OCR model match their pinned SHA-256"
  else
    problems+=("the bundled wasm or OCR model in $glp does not match its pinned SHA-256")
  fi
else
  problems+=("$glp or its replace line in go.mod is missing")
fi

# ---------------------------------------------------------------------------
step "Runtime (not needed to build)"
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then ok "display found"; else warn "no DISPLAY or WAYLAND_DISPLAY; the app needs a desktop session to run"; fi
if command -v gdbus >/dev/null && gdbus introspect --session --dest org.freedesktop.secrets --object-path /org/freedesktop/secrets >/dev/null 2>&1; then
  ok "Secret Service is running"
else
  warn "no Secret Service reachable; the app cannot save API keys until a keyring (for example gnome-keyring) runs"
fi

if [ "$check_only" = 1 ]; then
  echo
  for p in "${problems[@]+"${problems[@]}"}"; do echo "  problem  $p"; done
  if [ "${#problems[@]}" -eq 0 ] && [ "${#missing_pkgs[@]}" -eq 0 ]; then echo "Ready to build."
  else echo "Not ready. Run ./scripts/build-linux.sh to install the missing packages and build."; fi
  exit 0
fi

# ---------------------------------------------------------------------------
if [ "${#missing_pkgs[@]}" -gt 0 ]; then
  step "Installing ${#missing_pkgs[@]} package(s) with $mgr"
  [ "$use_sudo" = 1 ] || fail "missing packages: ${missing_pkgs[*]} (rerun without --no-sudo, or install them by hand)"
  "${install_cmd[@]}" "${missing_pkgs[@]}"
  # A freshly installed node may now satisfy the check above.
  if ! command -v node >/dev/null; then problems+=("Node.js is still not on PATH after installing packages"); fi
fi
if [ "${#problems[@]}" -gt 0 ]; then
  for p in "${problems[@]}"; do echo "ERROR: $p" >&2; done
  exit 1
fi
for tool in pkg-config gcc npm; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done
pc_missing=()
for mod in gtk+-3.0 webkit2gtk-4.1 libsecret-1; do
  pkg-config --exists "$mod" || pc_missing+=("$mod")
done
[ "${#pc_missing[@]}" -eq 0 ] || fail "pkg-config cannot find: ${pc_missing[*]}"

# ---------------------------------------------------------------------------
step "Go dependencies"
go mod download
go mod verify

if [ "$skip_frontend" != "1" ]; then
  step "Frontend"
  # npm ci gives exactly the versions in package-lock.json; rerun it when the lock changes.
  stamp="frontend/node_modules/.verity-lock.sha256"
  lock_sum="$(sha256sum frontend/package-lock.json | cut -c1-64)"
  if [ ! -f "$stamp" ] || [ "$(cat "$stamp")" != "$lock_sum" ]; then
    npm --prefix frontend ci --no-audit --no-fund
    printf '%s\n' "$lock_sum" > "$stamp"
  else
    ok "frontend/node_modules matches package-lock.json"
  fi
  npm --prefix frontend run build
else
  [ -f frontend/dist/index.html ] || fail "SKIP_FRONTEND=1 but frontend/dist is empty"
fi

# ---------------------------------------------------------------------------
# 'purego' keeps transitive assembly #include paths inside -trimpath (DA-18).
effective_tags="purego"
[ -n "$go_tags" ] && effective_tags="purego,$go_tags"

if [ "$run_tests" = 1 ]; then
  step "Tests"
  go vet -tags "$effective_tags" ./...
  go test -tags "$effective_tags" -count=1 ./...
  (cd frontend && node --test test/*.test.mjs)
  echo "Browser tests are not run here; run them with: npm --prefix frontend test"
fi

# ---------------------------------------------------------------------------
pkg_name="${bin_name}-${version}-linux-${arch}"
stage="$out_dir/$pkg_name"
step "Building $bin_name ($arch, tags=$effective_tags)"
rm -rf "$stage" "$out_dir/$pkg_name.tar.gz" "$out_dir/$pkg_name.tar.gz.sha256"
mkdir -p "$stage"
CGO_ENABLED=1 GOOS=linux GOARCH="$goarch" go build \
  -trimpath -buildvcs=false -ldflags="-s -w" -tags "$effective_tags" \
  -o "$stage/$bin_name" ./cmd/desktop

cp scripts/linux/install.sh scripts/linux/uninstall.sh scripts/linux/verity.desktop scripts/linux/README.txt "$stage/"
chmod 0755 "$stage/$bin_name" "$stage/install.sh" "$stage/uninstall.sh"

# Anonymity: refuse an archive whose binary embeds a home path (DA-18 scan).
if strings "$stage/$bin_name" | grep -Eq "(^|[^A-Za-z])/home/[a-z_][a-z0-9_-]*/"; then
  fail "binary contains a /home/<user>/ path"
fi

step "Packaging"
# Fixed owner, group and timestamp so the archive carries no username or build time.
(cd "$out_dir" && tar --sort=name --owner=0 --group=0 --numeric-owner \
  --mtime='2026-01-01 00:00:00 UTC' -czf "$pkg_name.tar.gz" "$pkg_name")
(cd "$out_dir" && sha256sum "$pkg_name.tar.gz" | tee "$pkg_name.tar.gz.sha256")

if [ "$do_install" = 1 ]; then
  step "Installing for this user"
  "$stage/install.sh"
fi
rm -rf "$stage"

echo
echo "Built: $out_dir/$pkg_name.tar.gz"
if [ "$do_install" = 1 ]; then echo "Run: $bin_name"; else echo "Install: tar -xzf $out_dir/$pkg_name.tar.gz -C $out_dir && $out_dir/$pkg_name/install.sh"; fi
