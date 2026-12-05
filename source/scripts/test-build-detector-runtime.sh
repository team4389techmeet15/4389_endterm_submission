#!/usr/bin/env bash
# Tests for scripts/build-detector-runtime.sh (docs/design/configuration.md, sections 8.1 and 11.2).
# It builds the detector into a temporary folder from the real build cache, which
# scripts/fetch-helper-binaries.sh fills, checks the result, and removes the folder.
# It never writes to the cache. Run from anywhere: bash scripts/test-build-detector-runtime.sh
set -uo pipefail

src="$(cd "$(dirname "$0")/.." && pwd)"
build="$src/scripts/build-detector-runtime.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/al-detector-test.XXXXXX")"
work="$(cd "$work" && pwd -P)"
trap 'rm -rf "$work"' EXIT
failures=0

pass() { printf 'ok    %s\n' "$1"; }

fail() {
  printf 'FAIL  %s: %s\n' "$1" "$2"
  failures=$((failures + 1))
}

mkdir "$work/Resources"
if ! "$BASH" "$build" "$work/Resources" > "$work/build.log" 2>&1; then
  sed 's/^/      build: /' "$work/build.log" | tail -n 40
  fail "build" "build-detector-runtime.sh failed"
  exit 1
fi
pass "build"
det="$work/Resources/detector"
py="$det/python/bin/python3"

# check_pyc DIR: prints each .py under DIR that has no .pyc, or one that Python would check
# against its source or recompile. Such a file would make Python write into the signed bundle.
check_pyc() {
  "$py" -I -B - "$1" << 'PY'
import importlib.util, os, sys
for root, dirs, files in os.walk(sys.argv[1]):
    for name in files:
        if not name.endswith('.py'):
            continue
        path = os.path.join(root, name)
        try:
            with open(importlib.util.cache_from_source(path), 'rb') as f:
                header = f.read(8)
        except OSError:
            print('no .pyc:', os.path.relpath(path, sys.argv[1]))
            continue
        # Flags 1: hash-based and never checked against the source (PEP 552).
        if header[:4] != importlib.util.MAGIC_NUMBER or int.from_bytes(header[4:8], 'little') != 1:
            print('not unchecked-hash:', os.path.relpath(path, sys.argv[1]))
PY
}
out="$(check_pyc "$det/python")"
if [ -n "$out" ]; then
  fail "every .py under python/ has an unchecked-hash .pyc" "$(printf '%s\n' "$out" | head -n 5) ($(printf '%s\n' "$out" | wc -l | tr -d ' ') files)"
else
  pass "every .py under python/ has an unchecked-hash .pyc"
fi

mkdir "$work/home"
if HOME="$work/home" "$py" -I -B -c 'import redefiner, torch' > "$work/import.log" 2>&1; then
  pass "the bundled python imports redefiner and torch"
else
  fail "the bundled python imports redefiner and torch" "$(tail -n 5 "$work/import.log")"
fi

# The detector does not import tkinter, and the Tcl/Tk libraries ship with no license file, so
# the build leaves out tkinter, idlelib, turtledemo and Tcl/Tk.
tk="$(cd "$det/python" && find . \( -name 'tkinter' -o -name '_tkinter*' -o -name 'idlelib' -o -name 'turtledemo' \
  -o -name 'idle3*' -o -name 'libtcl*' -o -name 'libtk*' -o -name 'tcl[0-9]*' -o -name 'tk[0-9]*' \
  -o -name 'itcl[0-9]*' -o -name 'thread[0-9]*' \) -prune -print | sed 's|^\./||' | LC_ALL=C sort)"
if [ -n "$tk" ]; then
  fail "the runtime holds no tkinter, idlelib, turtledemo or Tcl/Tk" "$(printf '%s\n' "$tk" | head -n 8 | tr '\n' ' ')"
else
  pass "the runtime holds no tkinter, idlelib, turtledemo or Tcl/Tk"
fi
if out="$(HOME="$work/home" "$py" -I -B -c 'import tkinter' 2>&1)"; then
  fail "import tkinter fails" "it worked"
elif ! printf '%s' "$out" | grep -q "No module named 'tkinter'\|No module named '_tkinter'"; then
  fail "import tkinter fails" "wrong reason: $(printf '%s' "$out" | tail -n 1)"
else
  pass "import tkinter fails"
fi

# The detector runs no pip, so the build removes it once the wheels are installed.
pip="$(cd "$det/python" && find . \( -path './lib/python3.*/site-packages/pip' -o -path './lib/python3.*/site-packages/pip-*.dist-info' \
  -o -path './lib/python3.*/ensurepip' -o -path './bin/pip*' \) -prune -print | sed 's|^\./||' | LC_ALL=C sort)"
if [ -n "$pip" ]; then
  fail "the runtime holds no pip" "$(printf '%s\n' "$pip" | head -n 8 | tr '\n' ' ')"
else
  pass "the runtime holds no pip"
fi
if out="$(HOME="$work/home" "$py" -I -B -c 'import pip' 2>&1)"; then
  fail "import pip fails" "it worked"
elif ! printf '%s' "$out" | grep -q "No module named 'pip'"; then
  fail "import pip fails" "wrong reason: $(printf '%s' "$out" | tail -n 1)"
else
  pass "import pip fails"
fi

# Contributor lists are not license notices, so the build strips them.
contrib="$(cd "$det/python" && find . -type f \( -iname 'AUTHORS' -o -iname 'AUTHORS.*' -o -iname 'CONTRIBUTORS' \
  -o -iname 'CONTRIBUTORS.*' -o -iname 'CREDITS' -o -iname 'CREDITS.*' -o -iname 'THANKS' -o -iname 'THANKS.*' \
  -o -iname 'MAINTAINERS' -o -iname 'MAINTAINERS.*' -o -iname 'ACKS' -o -iname 'ACKS.*' \) \
  ! -name '*.py' ! -name '*.pyc' -print | sed 's|^\./||' | LC_ALL=C sort)"
if [ -n "$contrib" ]; then
  fail "the runtime holds no contributor list" "$(printf '%s\n' "$contrib" | head -n 8 | tr '\n' ' ')"
else
  pass "the runtime holds no contributor list"
fi

# Every other license file that a package's RECORD lists in its dist-info stays.
missing="$("$py" -I -B - "$det/python" << 'PY'
import csv, glob, os, re, sys
notice = re.compile(r'(LICEN[CS]E|COPYING|NOTICE)', re.IGNORECASE)
contributors = re.compile(r'(AUTHORS|CONTRIBUTORS|CREDITS|THANKS|MAINTAINERS|ACKS)(\.[^.]+)?', re.IGNORECASE)
for info in sorted(glob.glob(os.path.join(sys.argv[1], 'lib/python3.*/site-packages/*.dist-info'))):
    site = os.path.dirname(info)
    with open(os.path.join(info, 'RECORD'), newline='') as f:
        for row in csv.reader(f):
            parts = row[0].split('/')
            if parts[0] != os.path.basename(info) or contributors.fullmatch(parts[-1]):
                continue
            if (len(parts) > 2 and parts[1] == 'licenses') or (len(parts) == 2 and notice.match(parts[1])):
                if not os.path.isfile(os.path.join(site, row[0])):
                    print(row[0])
PY
)"
if [ -n "$missing" ]; then
  fail "every license file of a dist-info stays" "$(printf '%s\n' "$missing" | head -n 5 | tr '\n' ' ')"
else
  pass "every license file of a dist-info stays"
fi

# Without -B, Python writes a .pyc for any module it has to compile, so this run must leave the
# bundle as it was.
touch "$work/marker"
sleep 1
HOME="$work/home" "$py" -I -c 'import redefiner, torch, transformers, tokenizers, safetensors' > /dev/null 2>&1
written="$(find "$det" -newer "$work/marker" -print | head -n 5)"
if [ -n "$written" ]; then
  fail "importing the packages writes nothing into the bundle" "$written"
else
  pass "importing the packages writes nothing into the bundle"
fi

for f in LICENSE NOTICE; do
  if [ -f "$det/model/$f" ]; then
    pass "model/$f exists"
  else
    fail "model/$f exists" "missing"
  fi
done

listed="$("$py" -I -B -c 'import json, sys; print("\n".join(sorted(json.load(open(sys.argv[1]))["files"])))' "$src/scripts/detector/model-manifest.json")"
found="$(cd "$det/model" && find . \( -type f -o -type l \) | sed 's|^\./||' | LC_ALL=C sort)"
if [ "$found" = "$(printf '%s\n' "$listed" | LC_ALL=C sort)" ]; then
  pass "model/ holds exactly the manifest's files"
else
  fail "model/ holds exactly the manifest's files" "$(diff <(printf '%s\n' "$listed" | LC_ALL=C sort) <(printf '%s\n' "$found") | head -n 5)"
fi

for f in server.py policy.txt model-manifest.json; do
  if cmp -s "$det/$f" "$src/scripts/detector/$f"; then
    pass "detector/$f is the repository's copy"
  else
    fail "detector/$f is the repository's copy" "missing or different"
  fi
done

# verify DIR: runs server.py's verify_manifest on DIR with the bundled python.
verify() {
  "$py" -I -B -c '
import json, sys
sys.path.insert(0, sys.argv[1])
from server import verify_manifest
try:
    verify_manifest(sys.argv[2], json.load(open(sys.argv[3])))
except ValueError as e:
    print(e)
    sys.exit(1)
' "$det" "$1" "$det/model-manifest.json"
}
if out="$(verify "$det/model")"; then
  pass "the built model passes verify_manifest"
else
  fail "the built model passes verify_manifest" "$out"
fi
# A clone shares the unchanged blocks, so the copy costs one block of disk.
cp -c -R "$det/model" "$work/changed"
"$py" -I -B -c '
import os, sys
with open(sys.argv[1], "r+b") as f:
    f.seek(os.path.getsize(sys.argv[1]) // 2)
    b = f.read(1)
    f.seek(-1, 1)
    f.write(bytes([b[0] ^ 1]))
' "$work/changed/model.safetensors"
if out="$(verify "$work/changed")"; then
  fail "a model with one changed byte fails verify_manifest" "it passed"
elif [ "$out" != "model file model.safetensors does not match its SHA-256" ]; then
  fail "a model with one changed byte fails verify_manifest" "wrong reason: $out"
else
  pass "a model with one changed byte fails verify_manifest"
fi
rm -rf "$work/changed"

# Every Mach-O file under python/ carries a valid signature of this build, not its upstream one.
macho=()
while IFS= read -r -d '' f; do
  case "$(file -b "$f")" in
    Mach-O*) macho+=("$f") ;;
  esac
done < <(find "$det/python" -type f -print0)
bad=""
for f in ${macho[@]+"${macho[@]}"}; do
  if ! codesign --verify --strict "$f" 2> /dev/null; then
    bad="$bad ${f#"$det/"}"
  elif codesign -dv "$f" 2>&1 | grep -q 'flags=.*linker-signed'; then
    bad="$bad ${f#"$det/"}(linker-signed)"
  fi
done
if [ "${#macho[@]}" -eq 0 ]; then
  fail "every Mach-O file under python/ is signed" "found no Mach-O file"
elif [ -n "$bad" ]; then
  fail "every Mach-O file under python/ is signed" "$(printf '%s' "$bad" | cut -c 1-400)"
else
  pass "every Mach-O file under python/ is signed (${#macho[@]} files)"
fi

# The build folder must not reach the bundle: through it the builder's home folder would.
leaks="$(grep -rlF -- "$work" "$det" 2> /dev/null | head -n 5)"
if [ -n "$leaks" ]; then
  fail "no file names the build folder" "$leaks"
else
  pass "no file names the build folder"
fi

mv "$work/Resources" "$work/Moved"
if HOME="$work/home" "$work/Moved/detector/python/bin/python3" -I -B -c 'import redefiner, torch' > "$work/import.log" 2>&1; then
  pass "the runtime still works after a move"
else
  fail "the runtime still works after a move" "$(tail -n 5 "$work/import.log")"
fi

# A second build into a folder that already holds a detector must not touch it.
mkdir -p "$work/again/detector"
touch "$work/again/detector/keep"
if "$BASH" "$build" "$work/again" > "$work/again.log" 2>&1; then
  fail "a folder that already holds a detector is refused" "the build passed"
elif [ ! -f "$work/again/detector/keep" ]; then
  fail "a folder that already holds a detector is refused" "the build changed it"
else
  pass "a folder that already holds a detector is refused"
fi

if [ "$failures" -ne 0 ]; then
  printf '%d failed\n' "$failures"
  exit 1
fi
echo "all passed"
