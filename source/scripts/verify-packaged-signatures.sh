#!/usr/bin/env bash
# Checks the signatures of a packaged app bundle (docs/design/configuration.md, section 11.2; DA-20):
# the bundle verifies strictly with all its nested code, every Mach-O file in it verifies on its
# own, the app and the helper host app carry the hardened runtime, and the helper host app has no
# entitlements. scripts/verify-phase1-gate.sh checks the main app's entitlements.
# Usage: scripts/verify-packaged-signatures.sh path/to/Verity.app
set -euo pipefail

app="${1:?usage: verify-packaged-signatures.sh path/to/Verity.app}"
helper="$app/Contents/Helpers/AccessLayer Helpers.app"

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

[ -d "$helper" ] || fail "no helper host app in ${app##*/}"
codesign --verify --strict --deep "$app" 2> /dev/null || fail "${app##*/} does not verify with its nested code"

# Every Mach-O file in the bundle, found by its magic number, verifies on its own.
macho_list="$(mktemp "${TMPDIR:-/tmp}/verity-signatures.XXXXXX")"
trap 'rm -f "$macho_list"' EXIT
python3 -I -B - "$app" > "$macho_list" << 'PY'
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
PY
count=0
while IFS= read -r -d '' f; do
  codesign --verify --strict "$f" 2> /dev/null || fail "${f#"$app/"} does not verify"
  count=$((count + 1))
done < "$macho_list"
[ "$count" -gt 0 ] || fail "found no Mach-O file in ${app##*/}"

# signature_flags PATH: prints the flags of the code signature of PATH, such as "adhoc,runtime".
signature_flags() {
  codesign -dv "$1" 2>&1 | sed -n 's/^CodeDirectory .*flags=0x[0-9a-f]*(\([^)]*\)).*/\1/p'
}
for bundle in "$app" "$helper"; do
  case ",$(signature_flags "$bundle")," in
    *,runtime,*) ;;
    *) fail "${bundle##*/} is not signed with the hardened runtime" ;;
  esac
done
[ -z "$(codesign -d --entitlements - --xml "$helper" 2> /dev/null)" ] || fail "the helper host app has entitlements, and it must have none"

echo "Signatures ok: the bundle and its nested code, $count Mach-O files, the hardened runtime on the app and the helper host app, and no entitlements on the helper host app."
