#!/usr/bin/env bash
# Builds the frontend and the Go core of the iOS app (cmd/mobile) as a C archive.
#
#   scripts/build-ios-core.sh <iphoneos> <out dir>
#
# It writes <out dir>/libaccesslayer.a and libaccesslayer.h, and libal_native.a, the
# included Tor, Helios and detector (mobile/native), which the core calls, with the
# detector's compiled Metal shaders in default.metallib. The Xcode project
# (mobile/ios/AccessLayer.xcodeproj) runs it before compiling Swift.
set -euo pipefail

sdk_name="${1:?sdk: iphoneos}"
out="${2:?out dir}"
root="$(cd "$(dirname "$0")/.." && pwd)"
min_ios=17.0

# Xcode runs build scripts with a short PATH, so add the usual Go, Node and Rust folders.
export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:$HOME/go/bin:$HOME/.cargo/bin:/opt/homebrew/opt/rustup/bin:$PATH"

if [ "$sdk_name" != "iphoneos" ]; then
  echo "only physical iPhone builds are supported (sdk: iphoneos)" >&2
  exit 2
fi
target="arm64-apple-ios${min_ios}"
rust_target=aarch64-apple-ios
sdk="$(xcrun --sdk "$sdk_name" --show-sdk-path)"
mkdir -p "$out"

(cd "$root/frontend" && npm run build:mobile >/dev/null)

GOOS=ios GOARCH=arm64 CGO_ENABLED=1 \
  CC="$(xcrun --sdk "$sdk_name" -f clang)" \
  CGO_CFLAGS="-isysroot $sdk -target $target" \
  CGO_LDFLAGS="-isysroot $sdk -target $target" \
  go -C "$root" build -trimpath -tags mobile -ldflags=-s -buildmode=c-archive -o "$out/libaccesslayer.a" ./cmd/mobile

# Arti, Helios and the detector, with their build folder kept between builds. --locked builds
# the reviewed Cargo.lock. llama.cpp's Metal shaders are compiled here into default.metallib:
# embedded as source, the phone compiled all of them at every start (35 s on an A15) before
# the detector could answer.
IPHONEOS_DEPLOYMENT_TARGET="$min_ios" CMAKE_OSX_DEPLOYMENT_TARGET="$min_ios" \
  GGML_METAL_EMBED_LIBRARY=OFF GGML_METAL_TARGET_OS=ios \
  cargo build --locked --release --manifest-path "$root/mobile/native/Cargo.toml" --target "$rust_target" \
  --target-dir "$root/mobile/native/target" --lib
cp "$root/mobile/native/target/$rust_target/release/libal_native.a" "$out/libal_native.a"
metallib="$(find "$root/mobile/native/target/$rust_target/release/build" -path '*llama-cpp-sys-2*' -name default.metallib -print0 | xargs -0 ls -t | head -n 1)"
[ -n "$metallib" ] || { echo "llama.cpp built no default.metallib" >&2; exit 1; }
cp "$metallib" "$out/default.metallib"
