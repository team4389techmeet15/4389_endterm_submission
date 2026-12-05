// Mirrors crates/liteparse-wasm/build.rs of LiteParse 2.21.2 (Apache-2.0).
use std::env;
use std::path::Path;

fn main() {
    println!("cargo:rustc-check-cfg=cfg(have_libsetjmp)");
    if env::var("CARGO_CFG_TARGET_ARCH").unwrap_or_default() != "wasm32" {
        return;
    }
    // pdfium's libsetjmp.a redefines the __wasm_setjmp helpers that rustc emits; the
    // definitions are identical, so keep the first.
    println!("cargo:rustc-link-arg=--allow-multiple-definition");
    // A reactor module: the host calls _initialize once, then the exports.
    println!("cargo:rustc-link-arg=--no-entry");
    if let Ok(lib_path) = env::var("DEP_PDFIUM_LIB_PATH") {
        if Path::new(&lib_path).join("libsetjmp.a").exists() {
            println!("cargo:rustc-cfg=have_libsetjmp");
        }
    }
}
