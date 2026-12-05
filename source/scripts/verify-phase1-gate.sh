#!/usr/bin/env bash
# Verifies the Phase 1 macOS App Sandbox, frontend ESLint/build/test, and locked WKWebView security gates (DA-02, DA-04, DA-05, DA-18, DA-20),
# and the packaged helper host: nested signatures, an impostor host and a foreign client (docs/design/configuration.md, sections 5.2 and 11.2).
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

export PATH="/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"

if [ -f "$repo_root/frontend/package.json" ]; then
  echo "0. Linting, typechecking, building, and testing Preact frontend..."
  npm --prefix "$repo_root/frontend" run lint
  npm --prefix "$repo_root/frontend" run typecheck
  npm --prefix "$repo_root/frontend" run build
  npm --prefix "$repo_root/frontend" test

  if find "$repo_root/frontend/dist" -name '*.map' | grep -q .; then
    echo "ERROR: .map files found in frontend/dist (DA-05 / DA-18 violation)" >&2
    exit 1
  fi
  # The dev mock logs this marker at runtime, so it survives minification if it is bundled.
  if grep -rq 'AL_DEV_MOCK_BACKEND_7f3c' "$repo_root/frontend/dist"; then
    echo "ERROR: dev mock backend found in frontend/dist" >&2
    exit 1
  fi
  if grep -rn 'sourceMappingURL' "$repo_root/frontend/dist" >/dev/null 2>&1; then
    echo "ERROR: inline sourceMappingURL found in frontend/dist (DA-05 / DA-18 violation)" >&2
    exit 1
  fi

  echo "   Verifying ESLint rejects planted raw HTML sinks, preact/compat, and direct WebKit access..."
  set +e
  planted_out="$(cd "$repo_root/frontend" && npx eslint --stdin --stdin-filename src/planted.tsx <<'EOF' 2>&1
import "preact/compat/client";
const el = document.createElement("div");
el.innerHTML = "<b>x</b>";
el["outerHTML"] = "<b>y</b>";
el.insertAdjacentHTML("beforeend", "<b>z</b>");
window.document.write("x");
eval("1");
new window.Function("return 1");
export const Bad = () => <div dangerouslySetInnerHTML={{ __html: "x" }} />;
const { webkit } = window as unknown as { webkit: unknown };
const r = (window as unknown as Record<string, unknown>)["__alReceiveNotice"];
const p = (window as unknown as Record<string, unknown>)["__alPendingNotices"];
void webkit; void r; void p;
EOF
  )"
  planted_status=$?
  set -e
  if [ "$planted_status" -eq 0 ]; then
    echo "ERROR: ESLint unexpectedly exited 0 on planted violations" >&2
    exit 1
  fi
  for expected in \
    "preact/compat is disallowed" \
    "innerHTML is banned" \
    "outerHTML is banned" \
    "insertAdjacentHTML is banned" \
    "document.write is banned" \
    "eval can be harmful" \
    "new Function is banned" \
    "dangerouslySetInnerHTML is banned" \
    "Direct WebKit bridge access is confined" \
    "Notice subscription is confined" \
    "Notice buffering is confined"; do
    if ! printf '%s\n' "$planted_out" | grep -q "$expected"; then
      echo "ERROR: ESLint did not catch planted rule: $expected" >&2
      printf '%s\n' "$planted_out" >&2
      exit 1
    fi
  done
  echo "   Frontend checks passed."
fi

echo "1. Running go vet and go test -race (default, smoke, dev, internal)..."
go vet ./...
go vet -tags smoke ./...
go vet -tags dev ./...
go test -race -count=1 ./internal/...
go test -race -count=1 -tags smoke ./...
go test -race -count=1 ./...

echo "2. Building production macOS .app bundle..."
./scripts/build-macos-app.sh

echo "3. Verifying minimal App Sandbox entitlements..."
ent_xml="$(codesign -d --entitlements - --xml "$repo_root/build/AccessLayer.app" 2>/dev/null)"
python3 - "$ent_xml" <<'PY'
import plistlib, sys
data = plistlib.loads(sys.argv[1].encode("utf-8"))
expected = {
    "com.apple.security.app-sandbox": True,
    # DA-59: voice input needs the microphone; no camera or files.
    "com.apple.security.device.audio-input": True,
    "com.apple.security.network.client": True,
    "com.apple.security.network.server": True,
    # DA-31: read the one file the user picks in the native Attach dialog.
    "com.apple.security.files.user-selected.read-only": True,
}
if data != expected:
    sys.stderr.write(f"unexpected entitlements: got {data!r}, want {expected!r}\n")
    sys.exit(1)
print("Entitlements exact match:", sorted(data.keys()))
PY

echo "3b. Verifying nested signatures, the hardened runtime and the helper host app's entitlements..."
./scripts/verify-packaged-signatures.sh "$repo_root/build/AccessLayer.app"

echo "4. Verifying production binary excludes gate-only symbols and packaging refuses dev tag..."
if nm -gU "$repo_root/build/AccessLayer.app/Contents/MacOS/accesslayer" 2>/dev/null | grep -Eq 'al_eval_js_async|alGoEvalJSDone|al_probe_|al_get_security_stats|al_send_edit_action|alGoOnPageLoaded'; then
  echo "ERROR: gate-only symbol leaked into production binary" >&2
  exit 1
fi
if strings "$repo_root/build/AccessLayer.app/Contents/MacOS/accesslayer" 2>/dev/null | grep -Eq 'AL_GATE_TOUR_DIR|AL_GATE_WEBCONTENT_PID'; then
  echo "ERROR: gate-only marker leaked into production binary" >&2
  exit 1
fi
if GO_TAGS=dev SKIP_FRONTEND=1 ./scripts/build-macos-app.sh >/dev/null 2>&1; then
  echo "ERROR: build-macos-app.sh unexpectedly allowed GO_TAGS=dev" >&2
  exit 1
fi
echo "Production symbol and packaging checks passed."

echo "5. Building and running packaged App Sandbox + WebView security gate..."
gate_tags="gate"
if [ -n "${GATE_EXTRA_TAGS:-}" ]; then
  gate_tags="gate,${GATE_EXTRA_TAGS}"
fi
OUT_DIR="$repo_root/build/gate" APP_NAME=AccessLayerGate GO_TAGS="$gate_tags" SKIP_FRONTEND=1 ./scripts/build-macos-app.sh

outside_file="$HOME/.accesslayer-sandbox-gate-probe-$$"
printf 'unrelated-synthetic-user-file' > "$outside_file"
gate_err="$(mktemp "${TMPDIR:-/tmp}/al-gate-err.XXXXXX")"
impostor_bytes="$(mktemp "${TMPDIR:-/tmp}/al-gate-impostor.XXXXXX")"
# The helper host's socket in the app's container (cmd/helperhost/paths.go). The gate app has the
# same bundle identifier as the app, so it shares the container.
sock_dir="$HOME/Library/Containers/org.accesslayer.desktop/Data/tmp"
sock="$sock_dir/hh.sock"
host_bin="$repo_root/build/gate/AccessLayerGate.app/Contents/Helpers/AccessLayer Helpers.app/Contents/MacOS/helperhost"
lock_pid=""
nc_pid=""
host_pid=""
# Stops only the processes this script started. The EXIT trap calls it.
# shellcheck disable=SC2329
cleanup() {
  for pid in "$nc_pid" "$host_pid" "$lock_pid"; do
    if [ -n "$pid" ]; then
      kill "$pid" 2> /dev/null || true
    fi
  done
  rm -f "$outside_file" "$gate_err" "$impostor_bytes"
}
trap cleanup EXIT

# A helper host of a running app holds the socket lock. The gate never stops a process it did
# not start, so it stops here instead.
mkdir -p "$sock_dir"
if pgrep -f 'AccessLayer Helpers.app/Contents/MacOS/helperhost' > /dev/null; then
  echo "ERROR: a helper host runs already; quit Access Layer and run the gate again" >&2
  exit 1
fi
# Hold the host's socket lock, so no host replaces the impostor's socket during the gate.
lock_ready="$(mktemp "${TMPDIR:-/tmp}/al-gate-lock.XXXXXX")"
perl -e 'use Fcntl qw(:flock); open(my $f, ">>", $ARGV[0]) or die "open: $!\n"; flock($f, LOCK_EX | LOCK_NB) or die "the socket lock is held\n"; open(my $r, ">", $ARGV[1]) or die; print $r "ok\n"; close $r; sleep 900' \
  "$sock.lock" "$lock_ready" &
lock_pid=$!
for _ in $(seq 1 50); do
  [ -s "$lock_ready" ] && break
  kill -0 "$lock_pid" 2> /dev/null || break
  sleep 0.1
done
[ -s "$lock_ready" ] || { rm -f "$lock_ready"; echo "ERROR: could not take the helper host's socket lock" >&2; exit 1; }
rm -f "$lock_ready"
# The lock is held, so a socket file left here belongs to no host.
rm -f "$sock"
/usr/bin/nc -lU "$sock" > "$impostor_bytes" &
nc_pid=$!
for _ in $(seq 1 50); do
  [ -S "$sock" ] && break
  sleep 0.1
done
[ -S "$sock" ] || { echo "ERROR: the impostor listener did not start" >&2; exit 1; }

AL_GATE_OUTSIDE_FILE="$outside_file" \
  AL_GATE_LAUNCH_BROWSER="${AL_GATE_LAUNCH_BROWSER:-0}" \
  AL_GATE_EXTERNAL_KILL=1 \
  AL_GATE_IMPOSTOR=1 \
  "$repo_root/build/gate/AccessLayerGate.app/Contents/MacOS/accesslayer" 2>"$gate_err" &
gate_pid=$!

# Crash-recovery check: the sandboxed app may not signal its WebContent process, so the gate
# prints that PID and this script kills it, as jetsam or a crash would.
web_pid=""
for _ in $(seq 1 600); do
  web_pid="$(sed -n 's/^AL_GATE_WEBCONTENT_PID=\([0-9][0-9]*\)$/\1/p' "$gate_err" | head -n 1)"
  if [ -n "$web_pid" ] || ! kill -0 "$gate_pid" 2>/dev/null; then
    break
  fi
  sleep 0.1
done
if [ -n "$web_pid" ]; then
  # Only ever kill a WebKit content process, never whatever PID the app printed.
  case "$(ps -p "$web_pid" -o comm= 2>/dev/null)" in
    *WebContent*) kill -9 "$web_pid" || true ;;
    *) echo "refusing to kill PID $web_pid: not a WebKit content process" >&2 ;;
  esac
fi
set +e
wait "$gate_pid"
gate_status=$?
set -e
grep -v '^AL_GATE_WEBCONTENT_PID=' "$gate_err" >&2 || true

echo "6. Checking the impostor listener and a foreign client of the bundled helper host..."
kill "$nc_pid" 2> /dev/null || true
wait "$nc_pid" 2> /dev/null || true
nc_pid=""
rm -f "$sock"
if [ -s "$impostor_bytes" ]; then
  echo "ERROR: helperhost_impostor_refused: the app sent $(wc -c < "$impostor_bytes" | tr -d ' ') bytes to a host it did not verify" >&2
  gate_status=1
else
  echo "   helperhost_impostor_refused: the impostor listener received no byte"
fi
kill "$lock_pid" 2> /dev/null || true
wait "$lock_pid" 2> /dev/null || true
lock_pid=""

# Open the bundled host directly. A client that is not the gate app gets "forbidden", and no
# service starts. The gate then stops the host it opened.
"$host_bin" > /dev/null 2>&1 &
host_pid=$!
for _ in $(seq 1 200); do
  [ -S "$sock" ] && break
  kill -0 "$host_pid" 2> /dev/null || break
  sleep 0.1
done
foreign_ok=0
if [ -S "$sock" ]; then
  reply="$(printf '{"id":1,"op":"lease"}\n' | /usr/bin/nc -U -w 5 "$sock" || true)"
  sleep 1
  services="$(pgrep -f 'AccessLayerGate.app/Contents/(Helpers/AccessLayer Helpers.app/Contents/MacOS/(tor|anvil|helios)|Resources/detector/python)' || true)"
  if printf '%s' "$reply" | grep -q '"code":"forbidden"' && [ -z "$services" ]; then
    foreign_ok=1
  fi
  echo "   foreign client reply: $reply; service processes: ${services:-none}"
else
  echo "   the bundled host did not open its socket" >&2
fi
kill -TERM "$host_pid" 2> /dev/null || true
for _ in $(seq 1 120); do
  kill -0 "$host_pid" 2> /dev/null || break
  sleep 0.1
done
if kill -0 "$host_pid" 2> /dev/null; then
  echo "ERROR: the helper host that the gate opened did not stop" >&2
  gate_status=1
else
  host_pid=""
fi
if [ "$foreign_ok" = 1 ]; then
  echo "   helperhost_refuses_foreign_client: ok"
else
  echo "ERROR: helperhost_refuses_foreign_client failed" >&2
  gate_status=1
fi
exit "$gate_status"
