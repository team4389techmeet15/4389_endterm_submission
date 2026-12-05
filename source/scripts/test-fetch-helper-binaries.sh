#!/usr/bin/env bash
# Tests for scripts/fetch-helper-binaries.sh.
# Each case writes a lock with file:// URLs to fixtures in a temporary folder, so the tests
# download nothing and never touch the real build cache. The detector's model files come from
# a file:// folder, and pip reads its one fixture wheel from a local package index.
# Run from anywhere: bash scripts/test-fetch-helper-binaries.sh
set -uo pipefail

src="$(cd "$(dirname "$0")/.." && pwd)"
fetch="$src/scripts/fetch-helper-binaries.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failures=0
code=0

sha_of() {
  local out
  out="$(shasum -a 256 "$1")"
  printf '%s' "${out%% *}"
}

# row NAME VERSION URL SHA256 LICENSE: prints one lock row.
row() { printf '%s\t%s\t%s\t%s\t%s\n' "$@"; }

# Detector fixtures in $work/detector: a model manifest with one file and a requirements file
# with one wheel.
mkdir -p "$work/detector" "$work/model-src" "$work/index/fixture-pkg"
printf 'fixture weights\n' > "$work/model-src/weights.bin"
weights_sha="$(sha_of "$work/model-src/weights.bin")"
# write_manifest NAME SHA256: writes a model manifest that lists one file.
write_manifest() {
  printf '{"model": "fixture/model", "revision": "%s", "files": {"%s": "%s"}}\n' \
    "$(printf '%040d' 0)" "$1" "$2" > "$work/detector/model-manifest.json"
}
write_manifest weights.bin "$weights_sha"
wheel_name=fixture_pkg-1.0-py3-none-any.whl
python3 -I -c '
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    z.writestr("fixture_pkg/__init__.py", "")
    z.writestr("fixture_pkg-1.0.dist-info/METADATA", "Metadata-Version: 2.1\nName: fixture-pkg\nVersion: 1.0\n")
    z.writestr("fixture_pkg-1.0.dist-info/WHEEL", "Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
    z.writestr("fixture_pkg-1.0.dist-info/RECORD", "")
' "$work/index/fixture-pkg/$wheel_name"
wheel_sha="$(sha_of "$work/index/fixture-pkg/$wheel_name")"
printf '<a href="%s">%s</a>\n' "$wheel_name" "$wheel_name" > "$work/index/fixture-pkg/index.html"
# write_requirements SHA256: pins the fixture wheel to SHA256.
write_requirements() {
  printf 'fixture-pkg==1.0 \\\n    --hash=sha256:%s\n' "$1" > "$work/detector/requirements.txt"
}
write_requirements "$wheel_sha"

# run_fetch LOCK: runs the fetch script on LOCK with the test cache and records its exit status.
# PIP_CONFIG_FILE=/dev/null makes pip ignore the user's pip settings.
run_fetch() {
  AL_BINARIES_LOCK="$1" AL_BUILD_CACHE="$work/cache" AL_DETECTOR_DIR="$work/detector" \
    AL_MODEL_BASE_URL="file://$work/model-src" PIP_INDEX_URL="file://$work/index" PIP_CONFIG_FILE=/dev/null \
    "$BASH" "$fetch" < /dev/null > "$work/out" 2> "$work/err"
  code=$?
}

pass() { printf 'ok    %s\n' "$1"; }

fail() {
  printf 'FAIL  %s: %s\n' "$1" "$2"
  sed 's/^/      stdout: /' "$work/out"
  sed 's/^/      stderr: /' "$work/err"
  failures=$((failures + 1))
}

# expect NAME WANT_EXIT STDERR_TEXT [STDOUT_TEXT]: checks the last run_fetch.
# WANT_EXIT is 0 or 1, where 1 means any non-zero status.
expect() {
  local name="$1" want="$2" err_text="$3" out_text="${4:-}"
  if [ "$want" = 0 ] && [ "$code" -ne 0 ]; then
    fail "$name" "exit $code, want 0"
  elif [ "$want" != 0 ] && [ "$code" -eq 0 ]; then
    fail "$name" "exit 0, want non-zero"
  elif [ -n "$err_text" ] && ! grep -qF -- "$err_text" "$work/err"; then
    fail "$name" "stderr lacks: $err_text"
  elif [ -n "$out_text" ] && ! grep -qF -- "$out_text" "$work/out"; then
    fail "$name" "stdout lacks: $out_text"
  else
    pass "$name"
  fi
}

mkdir -p "$work/src"
printf 'fixture payload\n' > "$work/src/payload.tar.gz"
good="$(sha_of "$work/src/payload.tar.gz")"
wrong="$(printf '%064d' 0)"
cached="$work/cache/$good/payload.tar.gz"

row fixture 1.0 "file://$work/src/payload.tar.gz" "$wrong" - > "$work/lock"
run_fetch "$work/lock"
expect "wrong sha256 fails" 1 "sha256 mismatch"
if [ -e "$work/cache/$wrong/payload.tar.gz" ]; then
  fail "wrong sha256 leaves no cached file" "found $work/cache/$wrong/payload.tar.gz"
else
  pass "wrong sha256 leaves no cached file"
fi

row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" - > "$work/lock"
run_fetch "$work/lock"
expect "correct sha256 passes" 0 "" "ok    fixture sha256"
if cmp -s "$cached" "$work/src/payload.tar.gz"; then
  pass "correct sha256 caches the file under its sha256"
else
  fail "correct sha256 caches the file under its sha256" "no copy at $cached"
fi

touch -t 200001010000 "$cached"
touch -t 200001020000 "$work/marker"
run_fetch "$work/lock"
expect "second run passes" 0 "" "ok    fixture sha256"
if [ ! -f "$cached" ]; then
  fail "second run makes no copy" "no cached file"
elif [ "$cached" -nt "$work/marker" ]; then
  fail "second run makes no copy" "cached file was written again"
else
  pass "second run makes no copy"
fi

printf 'damaged\n' > "$cached"
run_fetch "$work/lock"
expect "damaged cached file passes" 0 ""
if cmp -s "$cached" "$work/src/payload.tar.gz"; then
  pass "damaged cached file is fetched again"
else
  fail "damaged cached file is fetched again" "cached file still differs"
fi

row fixture 1.0 "file://$work/src/absent.tar.gz" "$good" - > "$work/lock"
run_fetch "$work/lock"
expect "missing source file fails" 1 "download failed"
partials="$(find "$work/cache" -name '.partial.*')"
if [ -n "$partials" ]; then
  fail "missing source file leaves no partial file" "found $partials"
else
  pass "missing source file leaves no partial file"
fi

# A folder or a symbolic link at a cache path must fail, not pass as a cached file.
row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" - > "$work/lock"
rm -f "$cached"
mkdir "$cached"
run_fetch "$work/lock"
expect "folder at the cache path fails" 1 "is not a regular file"
if [ -n "$(ls -A "$cached")" ]; then
  fail "folder at the cache path gets no file" "found $(ls -A "$cached")"
else
  pass "folder at the cache path gets no file"
fi
rm -rf "$cached"
ln -s "$work/src/payload.tar.gz" "$cached"
run_fetch "$work/lock"
expect "symbolic link at the cache path fails" 1 "is not a regular file"
rm -f "$cached"
mkdir -p "$work/elsewhere"
cp "$work/src/payload.tar.gz" "$work/elsewhere/payload.tar.gz"
rm -rf "${cached%/*}"
ln -s "$work/elsewhere" "${cached%/*}"
run_fetch "$work/lock"
expect "symbolic link at the sha256 folder fails" 1 "is not a folder"
rm -f "${cached%/*}"

# The file name in a URL must not climb out of its cache folder.
row fixture 1.0 "file://$work/src/.." "$good" - > "$work/lock"
run_fetch "$work/lock"
expect "url naming .. fails" 1 "names no file"
mkdir -p "$work/src/a/b"
cp "$work/src/payload.tar.gz" "$work/src/escape.tar.gz"
row fixture 1.0 "file://$work/src/a/b/..%2F..%2Fescape.tar.gz" "$good" - > "$work/lock"
run_fetch "$work/lock"
expect "url with an escaped / fails" 1 "names no file"
if [ -e "$work/escape.tar.gz" ]; then
  fail "url with an escaped / writes nothing outside the cache" "found $work/escape.tar.gz"
else
  pass "url with an escaped / writes nothing outside the cache"
fi

run_fetch "$work/no-such.lock"
expect "missing lock fails" 1 "cannot read lock"

printf 'fixture\t1.0\tfile://%s\t%s\n' "$work/src/payload.tar.gz" "$good" > "$work/lock"
run_fetch "$work/lock"
expect "row with four fields fails" 1 "want 5 tab-separated fields"

row fixture 1.0 "file://$work/src/payload.tar.gz" "${good#?}" - > "$work/lock"
run_fetch "$work/lock"
expect "short sha256 in lock fails" 1 "not 64 lowercase hex"

{
  row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" -
  row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" -
} > "$work/lock"
run_fetch "$work/lock"
expect "duplicate name fails" 1 "duplicate name"

row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" - > "$work/lock"
mkdir -p "$work/emptybin"
AL_BINARIES_LOCK="$work/lock" AL_BUILD_CACHE="$work/cache" PATH="$work/emptybin" \
  "$BASH" "$fetch" < /dev/null > "$work/out" 2> "$work/err"
code=$?
expect "missing tool fails" 1 "missing tool: curl"

# Each archive whose publisher lists its SHA-256 must match its line in that list.
# Fields: archive row, list row, file name in the URL, file name in the list, list file name.
while read -r archive sums url_name file_name sums_file; do
  dir="$work/pairs/$archive"
  mkdir -p "$dir"
  printf '%s archive\n' "$archive" > "$dir/$file_name"
  archive_sha="$(sha_of "$dir/$file_name")"
  for variant in listed other-sha unlisted no-list-row; do
    case "$variant" in
      listed) printf '%s  other.tar.gz\n%s  %s\n' "$wrong" "$archive_sha" "$file_name" > "$dir/$sums_file" ;;
      other-sha) printf '%s  %s\n' "$wrong" "$file_name" > "$dir/$sums_file" ;;
      *) printf '%s  other.tar.gz\n' "$archive_sha" > "$dir/$sums_file" ;;
    esac
    {
      row "$archive" 1 "file://$dir/$url_name" "$archive_sha" -
      if [ "$variant" != no-list-row ]; then
        row "$sums" 1 "file://$dir/$sums_file" "$(sha_of "$dir/$sums_file")" -
      fi
    } > "$work/lock"
    run_fetch "$work/lock"
    case "$variant" in
      listed) expect "$archive matches its line in $sums" 0 "" "ok    $archive listed in $sums" ;;
      other-sha) expect "$sums with another sha256 for $archive fails" 1 "$sums lists sha256 $wrong" ;;
      unlisted) expect "$sums without $archive fails" 1 "not listed in $sums" ;;
      no-list-row) expect "lock without $sums row fails" 1 "lock has no $sums row" ;;
    esac
  done
done <<'EOF'
tor tor-sums tor-expert-bundle-test.tar.gz tor-expert-bundle-test.tar.gz sha256sums-signed-build.txt
foundry foundry-sha256 foundry_test.tar.gz foundry_test.tar.gz foundry_test.sha256
python python-sums cpython-1%2B2.tar.gz cpython-1+2.tar.gz SHA256SUMS
EOF

# The detector's model files and wheels.
rm -rf "$work/cache"
row fixture 1.0 "file://$work/src/payload.tar.gz" "$good" - > "$work/lock"
run_fetch "$work/lock"
expect "model file and wheel pass" 0 "" "ok    model:weights.bin sha256"
if cmp -s "$work/cache/$weights_sha/weights.bin" "$work/model-src/weights.bin"; then
  pass "model file is cached under its sha256"
else
  fail "model file is cached under its sha256" "no copy at $work/cache/$weights_sha/weights.bin"
fi
if cmp -s "$work/cache/wheels/$wheel_name" "$work/index/fixture-pkg/$wheel_name" && grep -qxF 'ok    wheels' "$work/out"; then
  pass "wheel is fetched into the wheels folder"
else
  fail "wheel is fetched into the wheels folder" "no copy at $work/cache/wheels/$wheel_name"
fi

mv "$work/index" "$work/index-away"
run_fetch "$work/lock"
expect "second run reads the wheel from the cache only" 0 "" "ok    wheels (cached)"
mv "$work/index-away" "$work/index"

printf 'damaged\n' > "$work/cache/wheels/$wheel_name"
run_fetch "$work/lock"
expect "damaged cached wheel passes" 0 "" "ok    wheels"
if cmp -s "$work/cache/wheels/$wheel_name" "$work/index/fixture-pkg/$wheel_name"; then
  pass "damaged cached wheel is fetched again"
else
  fail "damaged cached wheel is fetched again" "cached wheel still differs"
fi

write_requirements "$wrong"
run_fetch "$work/lock"
expect "wheel with another hash fails" 1 "wheels: pip download failed"
write_requirements "$wheel_sha"

write_manifest weights.bin "$wrong"
run_fetch "$work/lock"
expect "model file with another sha256 fails" 1 "model:weights.bin: sha256 mismatch"
if [ -e "$work/cache/$wrong/weights.bin" ]; then
  fail "model file with another sha256 leaves no cached file" "found $work/cache/$wrong/weights.bin"
else
  pass "model file with another sha256 leaves no cached file"
fi

for name in ../weights.bin sub/weights.bin .hidden; do
  write_manifest "$name" "$weights_sha"
  run_fetch "$work/lock"
  expect "model manifest name $name fails" 1 "bad model manifest"
done
write_manifest weights.bin "$weights_sha"

mv "$work/detector/requirements.txt" "$work/requirements.away"
run_fetch "$work/lock"
expect "missing requirements fails" 1 "cannot read requirements"
mv "$work/requirements.away" "$work/detector/requirements.txt"

if [ "$failures" -ne 0 ]; then
  printf '%d failed\n' "$failures"
  exit 1
fi
echo "all passed"
