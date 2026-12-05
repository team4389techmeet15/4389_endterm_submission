#!/usr/bin/env bash
# Builds wasm/goliteparse.wasm.gz from rust/ and records the sha256 of the uncompressed module.
#
# 1. Vendors liteparse 2.21.2 from crates.io into rust/vendor/liteparse and applies
#    rust/patches/liteparse-wasi.patch (reqwest without TLS on WASI).
# 2. Builds the reactor for wasm32-wasip1. liteparse-pdfium-sys downloads its pinned
#    pdfium-wasi-wasm archive and checks its sha256.
#
# 3. Rewrites pdfium's legacy exception-handling instructions as exnref, the form that
#    wazero supports, with binaryen's wasm-opt.
#
# Needs: rustup target add wasm32-wasip1, binaryen (wasm-opt), curl, tar, patch.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root/rust"

if [ ! -f vendor/liteparse/Cargo.toml ]; then
  mkdir -p vendor
  curl -fsSL --retry 3 -H 'User-Agent: goliteparse-build' -o vendor/liteparse.crate \
    https://static.crates.io/crates/liteparse/liteparse-2.21.2.crate
  # The crates.io index checksum of liteparse 2.21.2.
  echo "8b4b5f2c91052dc53880e18c80dbb41f94513dbff4cc686e1b4a9703b50bc84d  vendor/liteparse.crate" | shasum -a 256 -c -
  tar -xzf vendor/liteparse.crate -C vendor
  mv vendor/liteparse-2.21.2 vendor/liteparse
  rm vendor/liteparse.crate
  patch -d vendor -p1 <patches/liteparse-wasi.patch
fi

# Panic messages carry source paths: map every local prefix to a neutral name so the module
# holds no user name or home directory. RUSTFLAGS replaces rust/.cargo/config.toml, so the
# SIMD flag is repeated here.
cargo_home="${CARGO_HOME:-$HOME/.cargo}"
export RUSTFLAGS="-C target-feature=+simd128 \
  --remap-path-prefix=$cargo_home/registry/src=/cargo/registry/src \
  --remap-path-prefix=$cargo_home/git/checkouts=/cargo/git \
  --remap-path-prefix=$root=/goliteparse \
  --remap-path-prefix=$(rustc --print sysroot)=/rustc"
cargo build --release --locked --target wasm32-wasip1
wasm-opt --enable-exception-handling --enable-bulk-memory --enable-nontrapping-float-to-int \
  --enable-sign-ext --enable-mutable-globals --enable-multivalue --enable-reference-types --enable-simd \
  --translate-to-exnref -O2 \
  target/wasm32-wasip1/release/goliteparse_wasm.wasm -o "$root/wasm/goliteparse.wasm"
shasum -a 256 "$root/wasm/goliteparse.wasm" | cut -d' ' -f1 >"$root/wasm/goliteparse.wasm.sha256"
# -n leaves out the name and time, so the same module always compresses to the same bytes.
gzip -9 -n -c "$root/wasm/goliteparse.wasm" >"$root/wasm/goliteparse.wasm.gz"
if strings "$root/wasm/goliteparse.wasm" | grep -q -e "$HOME" -e "/Users/" -e "/home/"; then
  echo "build-wasm: the module still holds a local path" >&2
  exit 1
fi
rm "$root/wasm/goliteparse.wasm"
echo "wrote wasm/goliteparse.wasm.gz ($(wc -c <"$root/wasm/goliteparse.wasm.gz" | tr -d ' ') bytes)"
