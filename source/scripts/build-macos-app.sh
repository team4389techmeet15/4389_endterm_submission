#!/usr/bin/env bash
# Builds and ad-hoc signs the App-Sandboxed macOS arm64 desktop .app bundle (DA-18, DA-20).
# The bundle holds the unsandboxed helper host app in Contents/Helpers with the pinned tor,
# anvil and helios programs (docs/design/configuration.md, sections 5.1, 11.1 and 11.2), and the
# privacy detector in Contents/Resources/detector (section 8.1, scripts/build-detector-runtime.sh).
# The build reads those programs only from the build cache that
# scripts/fetch-helper-binaries.sh fills, and checks each SHA-256 again before it uses one.
# Environment: AL_BINARIES_LOCK (default cmd/desktop/helpers/binaries.lock) and
# AL_BUILD_CACHE (default ~/Library/Caches/accesslayer-build), as in the fetch script.
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

out_dir="${OUT_DIR:-$repo_root/build}"
app_name="${APP_NAME:-Verity}"
go_tags="${GO_TAGS:-}"
skip_frontend="${SKIP_FRONTEND:-0}"
lock="${AL_BINARIES_LOCK:-$repo_root/cmd/desktop/helpers/binaries.lock}"
cache="${AL_BUILD_CACHE:-$HOME/Library/Caches/accesslayer-build}"
app_bundle="$out_dir/${app_name}.app"
macos_dir="$app_bundle/Contents/MacOS"
resources_dir="$app_bundle/Contents/Resources"
helper_app="$app_bundle/Contents/Helpers/AccessLayer Helpers.app"
helper_macos="$helper_app/Contents/MacOS"
helper_resources="$helper_app/Contents/Resources"

die() {
  printf 'build-macos-app: %s\n' "$*" >&2
  exit 1
}

# Refuse packaging a dev-mode app bundle (dev mode disables WKContentWorld isolation and allows localhost),
# or one with the browser dev bridge, which opens a loopback HTTP server (devserver).
normalized_tags="$(printf '%s' "$go_tags" | tr ' ,' ',,')"
case ",$normalized_tags," in
  *,dev,*|*,devserver,*)
    echo "ERROR: refusing to package .app bundle with GO_TAGS containing 'dev' or 'devserver' ($go_tags)" >&2
    exit 1
    ;;
esac

stage="$(mktemp -d "${TMPDIR:-/tmp}/al-build.XXXXXX")"
trap 'rm -rf "$stage"' EXIT

# pinned_archive NAME: copies the cached file of lock row NAME into the stage folder, checks
# the SHA-256 of the copy, and prints the path of the copy. The build extracts only from that
# checked copy, so a change to the cache after the check cannot reach the bundle.
# cmd/desktop/helpers_lock_test.go checks the format and the required rows of the lock.
pinned_archive() {
  local name="$1" row url sha raw file src copy got
  row="$(awk -F '\t' -v n="$name" '$1 == n' "$lock")"
  [ -n "$row" ] || die "lock has no $name row: $lock"
  case "$row" in
    *$'\n'*) die "lock has more than one $name row: $lock" ;;
  esac
  IFS=$'\t' read -r _ _ url sha _ <<< "$row"
  # The cache layout of the fetch script: <cache>/<sha256>/<URL file name, percent escapes decoded>.
  raw="${url##*/}"
  printf -v file '%b' "${raw//%/\\x}"
  case "$file" in
    '' | . | .. | */*) die "url of $name names no file: $url" ;;
  esac
  src="$cache/$sha/$file"
  if [ ! -e "$src" ] && [ ! -L "$src" ]; then
    die "missing: $name ($src). Run scripts/fetch-helper-binaries.sh"
  fi
  if [ -L "$src" ] || [ ! -f "$src" ]; then
    die "not a regular file: $name ($src)"
  fi
  copy="$stage/archives/$name"
  mkdir -p "$stage/archives"
  cp "$src" "$copy"
  got="$(shasum -a 256 "$copy")"
  got="${got%% *}"
  [ "$got" = "$sha" ] || die "sha256 mismatch: $name: the lock pins $sha, the cache holds $got"
  printf '%s' "$copy"
}

# dylib_deps FILE: prints each library that the Mach-O FILE loads, one per line. It reads the
# load commands, because otool -L also prints a library's own install name, which is not a
# dependency (the pinned libevent's is a path on its build machine).
dylib_deps() {
  otool -arch all -l "$1" | awk '
    /^ *cmd LC_(LOAD|LOAD_WEAK|REEXPORT|LAZY_LOAD|LOAD_UPWARD)_DYLIB$/ { want = 1; next }
    want && /^ *name / { sub(/^ *name /, ""); sub(/ \(offset [0-9]+\)$/, ""); print; want = 0 }
  ' | sort -u
}

# check_deps FILE...: fails unless every library each FILE loads is on the system
# (/usr/lib/, /System/) or in the bundle through @executable_path/ or @loader_path/.
# A relative library must exist in the bundle. It is resolved against FILE's own folder,
# where each bundled program and its libraries sit.
check_deps() {
  local f deps dep target dir bundle_real
  bundle_real="$(cd "$app_bundle" && pwd -P)"
  for f in "$@"; do
    deps="$(dylib_deps "$f")" || die "cannot read the load commands of ${f##*/}"
    [ -n "$deps" ] || die "${f##*/} loads no library, so it is not a Mach-O program this build expects"
    while IFS= read -r dep; do
      case "$dep" in
        /usr/lib/* | /System/*) continue ;;
        @executable_path/* | @loader_path/*) ;;
        *) die "${f##*/} links $dep, which is outside the bundle and the system" ;;
      esac
      target="${f%/*}/${dep#@*_path/}"
      dir="$(cd "${target%/*}" 2> /dev/null && pwd -P)" || dir=""
      case "$dir/" in
        "$bundle_real"/*) ;;
        *) die "${f##*/} links $dep, which the bundle does not hold" ;;
      esac
      [ -f "$dir/${target##*/}" ] || die "${f##*/} links $dep, which the bundle does not hold"
    done <<< "$deps"
  done
}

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

# check_minos FILE...: fails when a Mach-O FILE needs a macOS newer than the app's floor.
check_minos() {
  local f versions v
  for f in "$@"; do
    versions="$(otool -arch all -l "$f" | awk '
      /^ *cmd LC_(BUILD_VERSION|VERSION_MIN_MACOSX)$/ { want = 1; next }
      want && ($1 == "minos" || $1 == "version") { print $2; want = 0 }
    ')" || die "cannot read the load commands of ${f##*/}"
    [ -n "$versions" ] || die "${f##*/} names no minimum macOS version"
    while IFS= read -r v; do
      version_le "$v" "$floor" || die "${f##*/} needs macOS $v, newer than the app's floor $floor"
    done <<< "$versions"
  done
}

# signature_flags PATH: prints the flags of the code signature of PATH, such as "adhoc,runtime".
signature_flags() {
  codesign -dv "$1" 2>&1 | sed -n 's/^CodeDirectory .*flags=0x[0-9a-f]*(\([^)]*\)).*/\1/p'
}

floor="$(plutil -extract LSMinimumSystemVersion raw "$repo_root/cmd/desktop/Info.plist")"

# lock_field NAME N: prints field N of lock row NAME (2 is the version, 3 the URL, 4 the SHA-256).
lock_field() {
  awk -F '\t' -v n="$1" -v f="$2" '$1 == n { print $f }' "$lock"
}

echo "Checking the pinned helper archives in $cache..."
tor_archive="$(pinned_archive tor)"
foundry_archive="$(pinned_archive foundry)"
helios_archive="$(pinned_archive helios)"

rm -rf "$app_bundle"
mkdir -p "$macos_dir" "$resources_dir" "$helper_macos" "$helper_resources/sandbox" "$helper_resources/tor"

echo "Bundling the pinned tor, anvil and helios..."
x="$stage/extract"
mkdir -p "$x/tor" "$x/foundry" "$x/helios"
tar -xzf "$tor_archive" -C "$x/tor" tor/tor 'tor/*.dylib' data/geoip data/geoip6
tar -xzf "$foundry_archive" -C "$x/foundry" anvil
tar -xzf "$helios_archive" -C "$x/helios" helios
third_party=()
for src in "$x/tor/tor/tor" "$x/tor/tor/"*.dylib "$x/foundry/anvil" "$x/helios/helios"; do
  install -m 0755 "$src" "$helper_macos/${src##*/}"
  third_party+=("$helper_macos/${src##*/}")
done
install -m 0644 "$x/tor/data/geoip" "$x/tor/data/geoip6" "$helper_resources/tor/"
profiles=("$repo_root"/cmd/desktop/helpers/sandbox/*.sb)
[ -f "${profiles[0]}" ] || die "no Seatbelt profiles in cmd/desktop/helpers/sandbox"
install -m 0644 "${profiles[@]}" "$helper_resources/sandbox/"
install -m 0644 "$repo_root/cmd/desktop/helpers/Info.plist" "$helper_app/Contents/Info.plist"
check_deps "${third_party[@]}"
check_minos "${third_party[@]}"

# It checks and signs each of its Mach-O files, so it must run before the apps are signed.
echo "Building the privacy detector..."
"$repo_root/scripts/build-detector-runtime.sh" "$resources_dir"

if [ "$skip_frontend" != "1" ] && [ -f "$repo_root/frontend/package.json" ]; then
  case ",$normalized_tags," in
    *,smoke,*) ;;
    *)
      echo "Building frontend bundle..."
      npm --prefix "$repo_root/frontend" run build
      ;;
  esac
fi

build_args=(
  -trimpath
  -buildvcs=false
  -ldflags="-s -w"
  -o "$macos_dir/accesslayer"
)
# Always include 'purego' so transitive gnark-crypto assembly #include paths
# cannot escape Go -trimpath and embed host $GOMODCACHE paths (DA-18).
effective_tags="purego"
if [ -n "$go_tags" ]; then
  effective_tags="purego,$go_tags"
fi
voice_ldflags=""
# Optional new Apple speech API engine (DA-60): link the Swift library built by
# scripts/build-voice-newapi-lib.sh. The Swift runtime ships with macOS, so the app links against
# the SDK's runtime stubs and loads the system copy from /usr/lib/swift.
if [ -n "${VOICE_NEWAPI_LIB_DIR:-}" ]; then
  [ -f "$VOICE_NEWAPI_LIB_DIR/lib/libalvoicenewapi.a" ] \
    || die "VOICE_NEWAPI_LIB_DIR has no lib/libalvoicenewapi.a; run scripts/build-voice-newapi-lib.sh"
  sdk_path="$(xcrun --sdk macosx --show-sdk-path)"
  toolchain_swift="$(dirname "$(dirname "$(xcrun --find swiftc)")")/lib/swift/macosx"
  effective_tags="$effective_tags,speechanalyzer"
  voice_ldflags=" -L$VOICE_NEWAPI_LIB_DIR/lib -L$sdk_path/usr/lib/swift -L$toolchain_swift -Wl,-rpath,/usr/lib/swift"
fi
build_args=(-tags "$effective_tags" "${build_args[@]}")
# The Go programs get the app's floor as their minimum macOS version. Without it, clang uses
# the SDK version, and the app would not start on an older supported macOS. The flag goes
# through CGO_CFLAGS and CGO_LDFLAGS, which Go's build cache keys on: with
# MACOSX_DEPLOYMENT_TARGET alone, Go links C objects that it cached for the SDK version.
go_env=(
  CGO_ENABLED=1 GOOS=darwin GOARCH=arm64
  "CGO_CFLAGS=${CGO_CFLAGS:--O2 -g} -mmacosx-version-min=$floor"
  "CGO_LDFLAGS=${CGO_LDFLAGS:--O2 -g} -mmacosx-version-min=$floor$voice_ldflags"
)

echo "Building macOS arm64 desktop binary (tags=${effective_tags})..."
env "${go_env[@]}" go build "${build_args[@]}" ./cmd/desktop

cp "$repo_root/cmd/desktop/Info.plist" "$app_bundle/Contents/Info.plist"
if [ -f "$repo_root/cmd/desktop/AppIcon.icns" ]; then
  cp "$repo_root/cmd/desktop/AppIcon.icns" "$resources_dir/AppIcon.icns"
fi

echo "Building the helper host..."
env "${go_env[@]}" go build -tags purego -trimpath -buildvcs=false -ldflags="-s -w" \
  -o "$helper_macos/helperhost" ./cmd/helperhost
# The document reader helper (Proposal DA-140) is pure Go. The helper host runs it under its
# own Seatbelt profile, without the hardened runtime, so it may compile WebAssembly.
echo "Building the document reader helper..."
env "${go_env[@]}" CGO_ENABLED=0 go build -tags purego -trimpath -buildvcs=false -ldflags="-s -w" \
  -o "$helper_macos/docreader" ./cmd/docreader
check_deps "$macos_dir/accesslayer" "$helper_macos/helperhost" "$helper_macos/docreader"
check_minos "$macos_dir/accesslayer" "$helper_macos/helperhost" "$helper_macos/docreader"

# Sign from the inside out (design section 11.2). The upstream programs carry ad hoc linker
# signatures, and the pinned tor's does not match its code, so macOS kills it at exec until
# it is signed again. They run under their own Seatbelt profiles and get no hardened runtime.
echo "Signing the pinned programs and libraries again..."
for f in "${third_party[@]}"; do
  codesign --force --sign - "$f"
done
codesign --force --sign - "$helper_macos/docreader"

# The notices go into the main app's Resources, so they must exist before that app is signed.
# tor runs here only to print its version, after it is signed again. The notices of the Go modules
# come from the build information of the two Go programs, so they run after both are built.
echo "Writing the license notices..."
# The license files that the notices copy (design section 11.3), each under its upstream name.
lic="$stage/licenses"
for pair in foundry-license-mit:foundry/LICENSE-MIT foundry-license-apache:foundry/LICENSE-APACHE \
  helios-license:helios/LICENSE tor-license-gpl3:tor/gpl-3.0.txt tokenizers-license:tokenizers/LICENSE \
  cpython-license-rst:cpython/license.rst cpython-hacl-license:cpython/hacl-star-LICENSE.txt; do
  # An assignment stops the build when pinned_archive fails; a substitution inside cp would not.
  checked="$(pinned_archive "${pair%%:*}")"
  mkdir -p "$lic/$(dirname "${pair#*:}")"
  cp "$checked" "$lic/${pair#*:}"
done
# The libraries that libpython links, each with its pinned license file, or the file that its license
# field names inside its pinned source archive.
pylib_args=()
for name in openssl bzip2 expat mpdecimal liblzma libffi libuuid; do
  row="python-lib-$name"
  checked="$(pinned_archive "$row")"
  member="$(lock_field "$row" 5)"
  mkdir -p "$lic/cpython-$name"
  if [ "$member" = "-" ]; then
    url="$(lock_field "$row" 3)"
    file="$lic/cpython-$name/${url##*/}"
    cp "$checked" "$file"
  else
    mkdir -p "$x/$row"
    tar -xf "$checked" -C "$x/$row" "$member"
    file="$lic/cpython-$name/${member##*/}"
    cp "$x/$row/$member" "$file"
  fi
  pylib_args+=(--python-library "$name=$(lock_field "$row" 2)=$file")
done
# The npm packages whose archives hold no license file get the notice that npm-licenses.tsv names.
npm_license_args=()
while IFS=$'\t' read -r spec notice; do
  case "$spec" in '' | '#'*) continue ;; esac
  case "$notice" in
    lock:*)
      row="${notice#lock:}"
      checked="$(pinned_archive "$row")"
      mkdir -p "$lic/npm/$row"
      url="$(lock_field "$row" 3)"
      raw="${url##*/}"
      printf -v file '%b' "${raw//%/\\x}"
      cp "$checked" "$lic/npm/$row/$file"
      npm_license_args+=(--npm-license "$spec=$lic/npm/$row/$file")
      ;;
    package:*) npm_license_args+=(--npm-license "$spec=${notice#package:}") ;;
    *) die "npm-licenses.tsv: bad notice for $spec: $notice" ;;
  esac
done < "$repo_root/cmd/desktop/helpers/npm-licenses.tsv"
tar -xzf "$tor_archive" -C "$x/tor" docs/tor.txt docs/libevent.txt docs/openssl.txt
tor_version="$("$helper_macos/tor" --version | sed -n 's/^Tor version \([0-9][0-9.]*\)[ .].*/\1/p')"
[ -n "$tor_version" ] || die "cannot read the version of the bundled tor"
python3 -I -B "$repo_root/scripts/collect-licenses.py" --resources "$resources_dir" \
  --tor-docs "$x/tor/docs" --tor-version "$tor_version" --tor-bundle-version "$(lock_field tor 2)" \
  --tor-archive-url "$(lock_field tor 3)" --tor-archive-sha256 "$(lock_field tor 4)" --gpl "$lic/tor/gpl-3.0.txt" \
  --foundry-version "$(lock_field foundry 2)" --foundry-license "$lic/foundry/LICENSE-MIT" \
  --foundry-license "$lic/foundry/LICENSE-APACHE" --helios-version "$(lock_field helios 2)" \
  --helios-license "$lic/helios/LICENSE" --python-version "$(lock_field python 2)" "${pylib_args[@]}" \
  --cpython-notice "$lic/cpython/license.rst" --cpython-notice "$lic/cpython/hacl-star-LICENSE.txt" \
  --package-license "tokenizers=$lic/tokenizers/LICENSE" \
  --asset-license "font-archivo=Archivo (variable font)=variable, latin and latin-ext subsets=OFL-1.1=$repo_root/frontend/src/assets/fonts/OFL.txt" \
  --asset-license "distortion-waves=distortion-waves=0.1.0=MIT=$repo_root/frontend/src/verity/licenses/distortion-waves-LICENSE.txt" \
  --go-module-root "$repo_root" \
  --go-binary "$macos_dir/accesslayer" --go-binary "$helper_macos/helperhost" --go-binary "$helper_macos/docreader" \
  --npm-root "$repo_root/frontend" --npm-root "$repo_root/internal/walletbridge" \
  --npm-bundled "$repo_root/internal/walletbridge=$repo_root/internal/walletbridge/bundled-packages.txt" \
  "${npm_license_args[@]}"
# The hardened runtime stops a same-user process from loading a library into either app
# while its cdhash still matches, which the helper host's peer check relies on.
echo "Signing the helper host app with the hardened runtime and no entitlements..."
codesign --force --sign - --options runtime "$helper_app"
echo "Ad-hoc signing with the hardened runtime and minimal App Sandbox entitlements..."
codesign --force --sign - --options runtime --entitlements "$repo_root/cmd/desktop/entitlements.plist" "$app_bundle"

echo "Checking the signatures..."
for f in "${third_party[@]}"; do
  codesign --verify --strict "$f"
  case ",$(signature_flags "$f")," in
    *,linker-signed,*) die "${f##*/} still has its upstream linker signature" ;;
  esac
done
for bundle in "$helper_app" "$app_bundle"; do
  case ",$(signature_flags "$bundle")," in
    *,runtime,*) ;;
    *) die "${bundle##*/} is not signed with the hardened runtime" ;;
  esac
done
[ -z "$(codesign -d --entitlements - --xml "$helper_app" 2> /dev/null)" ] \
  || die "the helper host app has entitlements, and it must have none"
codesign --verify --strict --deep "$app_bundle"

echo "Built and signed: $app_bundle"
