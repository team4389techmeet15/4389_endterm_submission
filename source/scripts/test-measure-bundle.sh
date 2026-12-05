#!/usr/bin/env bash
# Tests for scripts/measure-bundle.sh (docs/design/configuration.md, section 11.4).
# It builds a fake app bundle with files of 1, 10 and 100 bytes in known parts and checks each
# table row byte for byte. Run from anywhere: bash scripts/test-measure-bundle.sh
set -uo pipefail

src="$(cd "$(dirname "$0")/.." && pwd)"
measure="$src/scripts/measure-bundle.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/al-measure-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT
failures=0

pass() { printf 'ok    %s\n' "$1"; }

fail() {
  printf 'FAIL  %s: %s\n' "$1" "$2"
  failures=$((failures + 1))
}

# put PATH BYTES: writes a file of BYTES bytes at PATH inside the fake bundle.
app="$work/AccessLayer.app"
put() {
  mkdir -p "$(dirname "$app/$1")"
  head -c "$2" /dev/zero > "$app/$1"
}
helper="Contents/Helpers/AccessLayer Helpers.app/Contents"
put Contents/MacOS/accesslayer 100
put Contents/Info.plist 1
put "$helper/MacOS/helperhost" 10
put "$helper/MacOS/tor" 100
put "$helper/MacOS/libevent-2.1.7.dylib" 10
put "$helper/Resources/tor/geoip" 1
put "$helper/Resources/tor/geoip6" 1
put "$helper/MacOS/anvil" 100
put "$helper/MacOS/helios" 10
put "$helper/Resources/sandbox/tor.sb" 1
put "$helper/Info.plist" 1
put Contents/Resources/detector/python/bin/python3.12 100
put Contents/Resources/detector/python/lib/libpython3.12.dylib 10
put Contents/Resources/detector/python/lib/python3.12/os.py 1
put Contents/Resources/detector/python/lib/python3.12/site-packages/torch/a.so 100
put Contents/Resources/detector/python/lib/python3.12/site-packages/numpy/b.py 10
put Contents/Resources/detector/model/model.safetensors 100
put Contents/Resources/detector/model/LICENSE 1
put Contents/Resources/detector/server.py 10
put Contents/Resources/licenses/index.json 10
put Contents/Resources/licenses/tor/tor.txt 1
# A link counts once, through the file it names.
ln -s python3.12 "$app/Contents/Resources/detector/python/bin/python3"
# Spaces in a name must not split it.
put "Contents/Resources/detector/python/lib/python3.12/site-packages/a b/c d.txt" 1

out="$work/bundle-size.md"
if ! "$BASH" "$measure" "$app" "$out" > "$work/run.log" 2>&1; then
  fail "run" "$(tail -n 5 "$work/run.log")"
  exit 1
fi
pass "run"

# row LABEL BYTES: the table row for LABEL holds exactly BYTES bytes.
row() {
  local line
  line="$(grep -F "| $1 |" "$out")"
  if [ -z "$line" ]; then
    fail "row $1" "missing"
  elif [ "$(printf '%s' "$line" | awk -F '|' '{gsub(/ /, "", $3); print $3}')" != "$2" ]; then
    fail "row $1" "want $2 bytes, got: $line"
  else
    pass "row $1 = $2 bytes"
  fi
}
row "Main executable" 100
row "Helper host" 10
row "Tor" 112
row "Anvil" 100
row "Helios" 10
row "Python runtime" 111
row "Python packages" 111
row "Detector model" 101
row "License notices" 11
row "Whole bundle" 679

if grep -q '^Command: `scripts/measure-bundle.sh ' "$out" && grep -q '^Commit: `' "$out"; then
  pass "the header names the command and the commit"
else
  fail "the header names the command and the commit" "$(head -n 6 "$out")"
fi

if "$BASH" "$measure" "$work/missing.app" "$work/x.md" > /dev/null 2>&1 || [ -e "$work/x.md" ]; then
  fail "a missing bundle fails and writes nothing" "it passed or wrote a file"
else
  pass "a missing bundle fails and writes nothing"
fi

if [ "$failures" -ne 0 ]; then
  printf '%d failed\n' "$failures"
  exit 1
fi
echo "all passed"
