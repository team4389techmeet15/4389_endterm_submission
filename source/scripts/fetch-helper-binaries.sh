#!/usr/bin/env bash
# Downloads each file pinned in cmd/desktop/helpers/binaries.lock into the build cache and
# checks its SHA-256 before anything uses it (docs/design/configuration.md, section 11.1).
# A file lands at <cache>/<sha256>/<file name from its URL>.
# A cached file whose SHA-256 matches is not fetched again.
# For tor, foundry and python it also checks the archive's line in the checksum list that the
# publisher ships (rows tor-sums, foundry-sha256 and python-sums).
# It also fetches what the bundled privacy detector needs (design section 8.1): each model file
# that scripts/detector/model-manifest.json lists, checked like a lock row against its SHA-256,
# and the wheels of scripts/detector/requirements.txt into <cache>/wheels, which pip checks
# against the hashes in that file.
# The lock takes https:// URLs; file:// URLs serve scripts/test-fetch-helper-binaries.sh.
# Environment: AL_BINARIES_LOCK (default cmd/desktop/helpers/binaries.lock) and
# AL_BUILD_CACHE (default ~/Library/Caches/accesslayer-build, outside the repository).
# The tests also set AL_DETECTOR_DIR (default scripts/detector), AL_MODEL_BASE_URL (default the
# Hugging Face URL of the manifest's model at its revision) and pip's own PIP_* variables.
set -euo pipefail

die() {
  printf 'fetch-helper-binaries: %s\n' "$*" >&2
  exit 1
}

for tool in curl shasum mkdir mktemp mv rm python3; do
  command -v "$tool" > /dev/null 2>&1 || die "missing tool: $tool"
done

case "$0" in
  */*) script_dir="${0%/*}" ;;
  *) script_dir=. ;;
esac
repo_root="$(cd "$script_dir/.." && pwd)"
lock="${AL_BINARIES_LOCK:-$repo_root/cmd/desktop/helpers/binaries.lock}"
cache="${AL_BUILD_CACHE:-$HOME/Library/Caches/accesslayer-build}"
[ -f "$lock" ] && [ -r "$lock" ] || die "cannot read lock: $lock"

sha_re='^[0-9a-f]{64}$'
names=()
urls=()
shas=()
files=()
lineno=0
while IFS= read -r line || [ -n "$line" ]; do
  lineno=$((lineno + 1))
  case "$line" in
    '' | '#'*) continue ;;
  esac
  where="$lock:$lineno"
  tabs="${line//[!$'\t']/}"
  [ "${#tabs}" -eq 4 ] || die "$where: want 5 tab-separated fields"
  IFS=$'\t' read -r name version url sha license <<< "$line"
  for field in "$name" "$version" "$url" "$sha" "$license"; do
    case "$field" in
      '' | *' '*) die "$where: empty field or field with spaces" ;;
    esac
  done
  [[ $sha =~ $sha_re ]] || die "$where: sha256 of $name is not 64 lowercase hex digits"
  case "$url" in
    https://* | file://*) ;;
    *) die "$where: url of $name is not https" ;;
  esac
  for seen in ${names[@]+"${names[@]}"}; do
    [ "$seen" != "$name" ] || die "$where: duplicate name $name"
  done
  raw_file="${url##*/}"
  case "$raw_file" in
    *\\*) die "$where: url of $name has a backslash" ;;
  esac
  printf -v file '%b' "${raw_file//%/\\x}"
  case "$file" in
    '' | . | .. | */*) die "$where: url of $name names no file" ;;
  esac
  names+=("$name")
  urls+=("$url")
  shas+=("$sha")
  files+=("$file")
done < "$lock"
[ "${#names[@]}" -gt 0 ] || die "$lock: no rows"

detector_dir="${AL_DETECTOR_DIR:-$repo_root/scripts/detector}"
manifest="$detector_dir/model-manifest.json"
requirements="$detector_dir/requirements.txt"
[ -f "$manifest" ] && [ -r "$manifest" ] || die "cannot read model manifest: $manifest"
[ -f "$requirements" ] && [ -r "$requirements" ] || die "cannot read requirements: $requirements"
# Prints the model and its revision, then one "<sha256> <name>" line per model file. A name is
# one plain file name, so it can neither climb out of its cache folder nor change the URL.
manifest_check='
import json, re, sys
m = json.load(open(sys.argv[1]))
if not isinstance(m, dict) or not isinstance(m.get("files"), dict) or not m["files"]:
    sys.exit("no files")
model, revision = m.get("model"), m.get("revision")
if not isinstance(model, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*", model):
    sys.exit("bad model")
if not isinstance(revision, str) or not re.fullmatch(r"[0-9a-f]{40}", revision):
    sys.exit("bad revision")
print(model, revision)
for name, sha in sorted(m["files"].items()):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", name) or not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
        sys.exit("bad file entry")
    print(sha, name)
'
manifest_rows="$(python3 -I -c "$manifest_check" "$manifest" 2> /dev/null)" || die "bad model manifest: $manifest"
{
  read -r model revision
  model_base="${AL_MODEL_BASE_URL:-https://huggingface.co/$model/resolve/$revision}"
  while read -r sha name; do
    names+=("model:$name")
    urls+=("$model_base/$name")
    shas+=("$sha")
    files+=("$name")
  done
} <<< "$manifest_rows"

sha256_of() {
  local out
  out="$(shasum -a 256 "$1")" || die "cannot hash $1"
  printf '%s' "${out%% *}"
}

# row_index NAME: prints the index of the lock row NAME, or fails when there is none.
row_index() {
  local j=0
  while [ "$j" -lt "${#names[@]}" ]; do
    if [ "${names[$j]}" = "$1" ]; then
      printf '%s' "$j"
      return 0
    fi
    j=$((j + 1))
  done
  return 1
}

# listed_sha256 LIST FILE: prints the SHA-256 that the checksum list LIST gives for FILE.
listed_sha256() {
  local sum entry
  while read -r sum entry || [ -n "$sum" ]; do
    entry="${entry%$'\r'}"
    entry="${entry#\*}"
    if [ "$entry" = "$2" ]; then
      printf '%s' "$sum"
      return 0
    fi
  done < "$1"
  return 1
}

mkdir -p "$cache"
partial=""
trap '[ -z "$partial" ] || rm -f "$partial"' EXIT

i=0
while [ "$i" -lt "${#names[@]}" ]; do
  name="${names[$i]}"
  sha="${shas[$i]}"
  dest="$cache/$sha/${files[$i]}"
  # A link or a folder here would let a file pass as cached, or catch the download.
  if [ -L "$cache/$sha" ] || { [ -e "$cache/$sha" ] && [ ! -d "$cache/$sha" ]; }; then
    die "$name: $cache/$sha is not a folder"
  fi
  if [ -L "$dest" ] || { [ -e "$dest" ] && [ ! -f "$dest" ]; }; then
    die "$name: $dest is not a regular file"
  fi
  if [ -f "$dest" ] && [ "$(sha256_of "$dest")" = "$sha" ]; then
    printf 'ok    %s sha256 (cached)\n' "$name"
  else
    printf 'fetch %s %s\n' "$name" "${urls[$i]}"
    partial="$(mktemp "$cache/.partial.XXXXXX")"
    curl --fail --silent --show-error --location --tlsv1.2 \
      --proto '=https,file' --proto-redir '=https' \
      --output "$partial" "${urls[$i]}" || die "$name: download failed: ${urls[$i]}"
    got="$(sha256_of "$partial")"
    [ "$got" = "$sha" ] || die "$name: sha256 mismatch: lock pins $sha, download has $got"
    mkdir -p "$cache/$sha"
    mv -f "$partial" "$dest"
    partial=""
    printf 'ok    %s sha256\n' "$name"
  fi
  i=$((i + 1))
done

while read -r archive list; do
  a="$(row_index "$archive")" || continue
  l="$(row_index "$list")" || die "$archive: lock has no $list row"
  listed="$(listed_sha256 "$cache/${shas[$l]}/${files[$l]}" "${files[$a]}")" \
    || die "$archive: ${files[$a]} is not listed in $list"
  [ "$listed" = "${shas[$a]}" ] || die "$archive: $list lists sha256 $listed, lock pins ${shas[$a]}"
  printf 'ok    %s listed in %s\n' "$archive" "$list"
done << 'EOF'
tor tor-sums
foundry foundry-sha256
python python-sums
EOF

# pip checks every wheel against its hash in the requirements file. The first run reads only the
# cache, so a filled cache needs no network.
wheels="$cache/wheels"
if [ -L "$wheels" ] || { [ -e "$wheels" ] && [ ! -d "$wheels" ]; }; then
  die "wheels: $wheels is not a folder"
fi
mkdir -p "$wheels"
pip_download=(python3 -I -m pip download --disable-pip-version-check --progress-bar off
  --require-hashes --only-binary :all: --platform macosx_14_0_arm64 --python-version 3.12
  -d "$wheels" -r "$requirements")
if "${pip_download[@]}" --no-index --find-links "$wheels" > /dev/null 2>&1; then
  printf 'ok    wheels (cached)\n'
else
  printf 'fetch wheels of %s\n' "${requirements##*/}"
  "${pip_download[@]}" >&2 || die "wheels: pip download failed"
  printf 'ok    wheels\n'
fi

if row_index tor-sums-asc > /dev/null; then
  printf 'note  tor-sums signature: not checked here, see the comment in %s\n' "${lock##*/}"
fi
printf 'done  %d files in %s\n' "${#names[@]}" "$cache"
