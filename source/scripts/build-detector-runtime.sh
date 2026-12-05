#!/usr/bin/env bash
# Builds the bundled privacy detector into <Resources dir>/detector (docs/design/configuration.md,
# sections 8.1 and 11.2): the pinned relocatable Python (python-build-standalone) with the wheels
# of scripts/detector/requirements.txt, server.py with its policy and model manifest, and the
# model files that the manifest lists in detector/model.
# It reads only the build cache that scripts/fetch-helper-binaries.sh fills, and fails on a
# missing or mismatched archive, wheel or model file.
# Usage: scripts/build-detector-runtime.sh <Resources dir>
# Environment: AL_BINARIES_LOCK and AL_BUILD_CACHE, as in the fetch script.
set -euo pipefail

die() {
  printf 'build-detector-runtime: %s\n' "$*" >&2
  exit 1
}

[ "$#" -eq 1 ] || die "usage: build-detector-runtime.sh <Resources dir>"
[ -d "$1" ] || die "not a folder: $1"
resources="$(cd "$1" && pwd -P)"
det="$resources/detector"
# Fail instead of deleting, so a wrong argument never removes a folder.
[ ! -e "$det" ] && [ ! -L "$det" ] || die "$det already exists"

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
lock="${AL_BINARIES_LOCK:-$repo_root/cmd/desktop/helpers/binaries.lock}"
cache="${AL_BUILD_CACHE:-$HOME/Library/Caches/accesslayer-build}"
detector_src="$repo_root/scripts/detector"
floor="$(plutil -extract LSMinimumSystemVersion raw "$repo_root/cmd/desktop/Info.plist")"
stage="$(mktemp -d "${TMPDIR:-/tmp}/al-detector.XXXXXX")"
trap 'rm -rf "$stage"' EXIT

# The python row of the lock, in the cache layout of the fetch script:
# <cache>/<sha256>/<URL file name, percent escapes decoded>. The build extracts only from a
# checked copy, so a change to the cache after the check cannot reach the bundle.
row="$(awk -F '\t' '$1 == "python"' "$lock")"
[ -n "$row" ] || die "lock has no python row: $lock"
case "$row" in
  *$'\n'*) die "lock has more than one python row: $lock" ;;
esac
IFS=$'\t' read -r _ _ url sha _ <<< "$row"
raw="${url##*/}"
printf -v file '%b' "${raw//%/\\x}"
case "$file" in
  '' | . | .. | */*) die "url of python names no file: $url" ;;
esac
src="$cache/$sha/$file"
[ -e "$src" ] || [ -L "$src" ] || die "missing: python ($src). Run scripts/fetch-helper-binaries.sh"
[ -f "$src" ] && [ ! -L "$src" ] || die "not a regular file: python ($src)"
cp "$src" "$stage/python.tar.gz"
got="$(shasum -a 256 "$stage/python.tar.gz")"
[ "${got%% *}" = "$sha" ] || die "sha256 mismatch: python: the lock pins $sha, the cache holds ${got%% *}"

echo "Extracting the pinned Python..."
mkdir "$det"
tar -xzf "$stage/python.tar.gz" -C "$det" python
py="$det/python/bin/python3"
[ -x "$py" ] || die "the python archive holds no python/bin/python3"

echo "Installing the detector's wheels from the cache..."
wheels="$cache/wheels"
[ -d "$wheels" ] && [ ! -L "$wheels" ] || die "missing: $wheels. Run scripts/fetch-helper-binaries.sh"
ls -A "$det/python/bin" > "$stage/bin-before"
# --isolated ignores the builder's pip settings, and pip checks each wheel against its hash.
"$py" -I -m pip --isolated install --disable-pip-version-check --no-cache-dir --no-index \
  --find-links "$wheels" --require-hashes --only-binary :all: --no-compile --no-warn-script-location \
  -r "$detector_src/requirements.txt" > "$stage/pip.log" 2>&1 \
  || { cat "$stage/pip.log" >&2; die "pip install failed: a wheel is missing from $wheels or does not match its hash"; }
# pip writes console scripts whose first line names this build folder. The detector runs none.
ls -A "$det/python/bin" > "$stage/bin-after"
while IFS= read -r name; do
  rm -f "$det/python/bin/$name"
done < <(comm -13 "$stage/bin-before" "$stage/bin-after")

echo "Removing tkinter, idlelib, turtledemo and Tcl/Tk..."
# The detector imports none of them, and the archive ships the Tcl/Tk libraries with no license
# file. turtle.py stays: it is part of CPython, and without tkinter it fails at import.
pylib="$det/python/lib"
rm -rf "$pylib"/python3.*/tkinter "$pylib"/python3.*/idlelib "$pylib"/python3.*/turtledemo \
  "$pylib"/python3.*/lib-dynload/_tkinter.* "$pylib"/libtcl* "$pylib"/libtk* "$pylib"/tcl[0-9]* \
  "$pylib"/tk[0-9]* "$pylib"/itcl[0-9]* "$pylib"/thread[0-9]* "$det/python/bin"/idle3*

echo "Removing pip and the contributor lists..."
# The detector runs no pip once the wheels are installed. ensurepip holds a copy of the pip wheel.
rm -rf "$pylib"/python3.*/site-packages/pip "$pylib"/python3.*/site-packages/pip-*.dist-info \
  "$pylib"/python3.*/ensurepip "$det/python/bin"/pip*
# A contributor list is not a license notice, so it goes, and each license file stays. The names
# carry no source extension, so no module goes with them.
find -E "$det/python" -type f -iregex '.*/(AUTHORS|CONTRIBUTORS|CREDITS|THANKS|MAINTAINERS|ACKS)(\.(txt|md|rst))?' -delete

echo "Precompiling every Python file..."
# unchecked-hash: Python loads each .pyc without comparing it to its source, so it never writes
# into the signed bundle. -s keeps the build folder out of the paths that the .pyc files hold.
"$py" -I -m compileall -q -f -j 0 --invalidation-mode unchecked-hash -s "$det" "$det/python" \
  > "$stage/compileall.log" 2>&1 \
  || { cat "$stage/compileall.log" >&2; die "compileall failed"; }

echo "Copying server.py, its policy and the model..."
install -m 0644 "$detector_src/server.py" "$detector_src/policy.txt" "$detector_src/model-manifest.json" "$det/"
mkdir "$det/model"
# One "<sha256> <name>" line per model file. A name is one plain file name.
model_rows="$("$py" -I -B -c '
import json, re, sys
for name, sha in sorted(json.load(open(sys.argv[1]))["files"].items()):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", name) or not re.fullmatch(r"[0-9a-f]{64}", sha):
        sys.exit("bad file entry")
    print(sha, name)
' "$det/model-manifest.json")" || die "bad model manifest: $detector_src/model-manifest.json"
while read -r sha name; do
  src="$cache/$sha/$name"
  [ -f "$src" ] && [ ! -L "$src" ] || die "missing: model file $name ($src). Run scripts/fetch-helper-binaries.sh"
  # A clone shares the cached file's blocks, so the model costs no more disk.
  cp -c "$src" "$det/model/$name"
  chmod 0644 "$det/model/$name"
done <<< "$model_rows"
# server.py's own check of the copied files: every listed file with its SHA-256, and nothing else.
"$py" -I -B -c '
import json, sys
sys.path.insert(0, sys.argv[1])
from server import verify_manifest
try:
    verify_manifest(sys.argv[2], json.load(open(sys.argv[3])))
except ValueError as e:
    sys.exit(f"the model fails its manifest: {e}")
' "$det" "$det/model" "$det/model-manifest.json" || die "the copied model fails model-manifest.json"

# A link that leaves the detector folder breaks the app's signature and its move to another folder.
while IFS= read -r -d '' link; do
  target="$(readlink "$link")"
  case "$target" in
    /*) die "${link#"$det/"} links to an absolute path" ;;
  esac
  dir="$(cd "${link%/*}/${target%/*}" 2> /dev/null && pwd -P)" || dir=""
  [ "$target" = "${target%/*}" ] && dir="$(cd "${link%/*}" && pwd -P)"
  case "$dir/" in
    "$det"/*) ;;
    *) die "${link#"$det/"} links outside the detector folder" ;;
  esac
done < <(find "$det/python" -type l -print0)

# Every Mach-O file of the runtime: the interpreter, libpython, and the extension modules and
# libraries of the standard library and the installed packages.
macho=()
while IFS= read -r -d '' f; do
  macho+=("$f")
done < <("$py" -I -B -c '
import os, struct, sys
thin = {0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe}
for root, dirs, files in os.walk(sys.argv[1]):
    for name in files:
        path = os.path.join(root, name)
        if os.path.islink(path):
            continue
        with open(path, "rb") as f:
            head = f.read(8)
        if len(head) < 8:
            continue
        magic, count = struct.unpack(">II", head)
        # A fat header counts its slices; a Java class file has the same magic and a version.
        if struct.unpack("<I", head[:4])[0] in thin or (magic in (0xcafebabe, 0xcafebabf) and 0 < count < 20):
            sys.stdout.write(path + "\0")
' "$det/python")
[ "${#macho[@]}" -gt 0 ] || die "found no Mach-O file in the runtime"

# version_le A B: succeeds when the macOS version A is not newer than B.
version_le() {
  local IFS=. a b i
  read -r -a a <<< "$1"
  read -r -a b <<< "$2"
  for i in 0 1 2; do
    [ "${a[i]:-0}" -lt "${b[i]:-0}" ] && return 0
    [ "${a[i]:-0}" -gt "${b[i]:-0}" ] && return 1
  done
  return 0
}

# resolve FILE PATH: prints the file that a load path names for FILE, or nothing. The detector runs
# bin/python3, so @executable_path is the bin folder.
resolve() {
  local p
  case "$2" in
    @loader_path/*) p="${1%/*}/${2#@loader_path/}" ;;
    @executable_path/*) p="$det/python/bin/${2#@executable_path/}" ;;
    *) return 0 ;;
  esac
  local dir
  dir="$(cd "${p%/*}" 2> /dev/null && pwd -P)" || return 0
  [ -f "$dir/${p##*/}" ] && printf '%s' "$dir/${p##*/}"
}

echo "Checking the ${#macho[@]} Mach-O files against the macOS $floor floor and the bundle..."
# Each file must run on the app's floor, and each library it loads must be a system library or a
# file inside the detector folder: directly, or through one of the file's own LC_RPATH entries.
for f in "${macho[@]}"; do
  info="$(otool -arch all -l "$f" | awk '
    /^ *cmd / { cmd = $2; next }
    (cmd == "LC_BUILD_VERSION" && $1 == "minos") || (cmd == "LC_VERSION_MIN_MACOSX" && $1 == "version") { print "minos " $2; cmd = "" }
    cmd == "LC_RPATH" && $1 == "path" { sub(/^ *path /, ""); sub(/ \(offset [0-9]+\)$/, ""); print "rpath " $0; cmd = "" }
    cmd ~ /^LC_(LOAD|LOAD_WEAK|REEXPORT|LAZY_LOAD|LOAD_UPWARD)_DYLIB$/ && $1 == "name" { sub(/^ *name /, ""); sub(/ \(offset [0-9]+\)$/, ""); print "dep " $0; cmd = "" }
  ' | sort -u)" || die "cannot read the load commands of ${f#"$det/"}"
  rel="${f#"$det/"}"
  rpaths=()
  saw_minos=0
  while read -r kind value; do
    case "$kind" in
      minos)
        saw_minos=1
        version_le "$value" "$floor" || die "$rel needs macOS $value, newer than the app's floor $floor"
        ;;
      rpath) rpaths+=("$value") ;;
    esac
  done <<< "$info"
  [ "$saw_minos" = 1 ] || die "$rel names no minimum macOS version"
  while read -r kind dep; do
    [ "$kind" = dep ] || continue
    case "$dep" in
      /usr/lib/* | /System/*) continue ;;
      @rpath/*)
        found=""
        for rp in ${rpaths[@]+"${rpaths[@]}"}; do
          found="$(resolve "$f" "$rp/${dep#@rpath/}")"
          [ -z "$found" ] || break
        done
        ;;
      *) found="$(resolve "$f" "$dep")" ;;
    esac
    case "$found" in
      "$det"/*) ;;
      *) die "$rel loads $dep, which the detector folder does not hold" ;;
    esac
  done <<< "$info"
done

# The upstream files carry linker signatures. The main app's signature seals this folder, and
# codesign refuses unsigned nested code, so each file gets its own ad hoc signature first
# (design section 11.2). No hardened runtime: the runtime's library validation refuses ad hoc
# libraries from another signer, as it does for tor.
echo "Signing the Mach-O files..."
printf '%s\0' "${macho[@]}" | xargs -0 codesign --force --sign - > "$stage/codesign.log" 2>&1 \
  || { cat "$stage/codesign.log" >&2; die "signing failed"; }

echo "Built the detector: $det"
