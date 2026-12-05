// Copied from crates/liteparse-wasm/src/wasi_stubs.rs of LiteParse 2.21.2 (Apache-2.0).
//! Stub implementations of libc functions that pdfium's statically-linked
//! wasi-libc expects at runtime under the "env" module namespace.
//!
//! WASI preview1 syscalls (wasi_snapshot_preview1::*) cannot be stubbed from
//! Rust because they live in a different WASM import module namespace. Those
//! are provided in JavaScript — see packages/wasm/scripts/patch-wasi-imports.js.

// ---------------------------------------------------------------------------
// env:: stubs (libc / pthreads)
// ---------------------------------------------------------------------------

#[unsafe(no_mangle)]
pub extern "C" fn getpid() -> i32 {
    1
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_mutex_init(_mutex: *mut u8, _attr: *const u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_mutex_lock(_mutex: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_mutex_unlock(_mutex: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_mutex_destroy(_mutex: *mut u8) -> i32 {
    0
}

// ---------------------------------------------------------------------------
// setjmp / longjmp support (new WASM exception handling SjLj model)
//
// Chromium's clang uses the new WASM SjLj lowering where:
//   - __c_longjmp is a WebAssembly.Tag with 1 param (env: i32)
//   - __wasm_setjmp(env, label, table) — 3 params
//   - __wasm_setjmp_test(table, env) -> label — 2 params
//
// The table is a flat array of (env, label) pairs on the stack, zero-terminated.
//
// These are FALLBACK stubs, compiled only when the linked pdfium build ships no
// standalone libsetjmp.a (older releases that fold setjmp into libc.a). When
// libsetjmp.a IS present, build.rs sets `have_libsetjmp` and these are dropped
// so the real runtime resolves the symbols instead — critically its
// __wasm_longjmp actually throws the __c_longjmp tag, whereas the stub below can
// only trap. Leaving the stub in alongside libsetjmp.a lets it shadow the real
// implementation (link order under --allow-multiple-definition), which turns
// FreeType's setjmp error recovery on malformed fonts into a module abort.
// ---------------------------------------------------------------------------

#[cfg(not(have_libsetjmp))]
#[unsafe(no_mangle)]
pub extern "C" fn __wasm_setjmp(env: u32, label: u32, table: *mut u32) {
    unsafe {
        let mut i = 0;
        loop {
            if *table.add(i) == 0 {
                *table.add(i) = env;
                *table.add(i + 1) = label;
                *table.add(i + 2) = 0; // sentinel
                return;
            }
            i += 2;
        }
    }
}

#[cfg(not(have_libsetjmp))]
#[unsafe(no_mangle)]
pub extern "C" fn __wasm_setjmp_test(table: *const u32, env: u32) -> u32 {
    unsafe {
        let mut i = 0;
        loop {
            let stored_env = *table.add(i);
            if stored_env == 0 {
                return 0;
            }
            if stored_env == env {
                return *table.add(i + 1);
            }
            i += 2;
        }
    }
}

#[cfg(not(have_libsetjmp))]
#[unsafe(no_mangle)]
pub extern "C" fn __wasm_longjmp(_env: *mut u8, _val: i32) {
    // longjmp throws the __c_longjmp WASM exception tag, which we can't do
    // from Rust. Trap instead. This branch only compiles when no libsetjmp.a is
    // linked (see the module note above); with libsetjmp.a present the real
    // runtime provides a __wasm_longjmp that unwinds correctly.
    core::arch::wasm32::unreachable();
}

// ---------------------------------------------------------------------------
// goliteparse: condition variables. pdfium's static wasi-libc has no pthread_cond_*, and
// Rust std references them. The module is single-threaded, so nothing can signal a
// waiter: a wait returns at once, which callers treat as a spurious wakeup and re-check.
// ---------------------------------------------------------------------------

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_init(_cond: *mut u8, _attr: *const u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_destroy(_cond: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_signal(_cond: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_broadcast(_cond: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_wait(_cond: *mut u8, _mutex: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_cond_timedwait(_cond: *mut u8, _mutex: *mut u8, _abstime: *const u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_condattr_init(_attr: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_condattr_destroy(_attr: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_condattr_setclock(_attr: *mut u8, _clock: i32) -> i32 {
    0
}

// ---------------------------------------------------------------------------
// goliteparse: threads. The module has one thread. pthread_create fails with ENOTSUP,
// which std reports as ErrorKind::Unsupported; rayon then runs its pool on the calling
// thread instead of spawning workers.
// ---------------------------------------------------------------------------

/// `__WASI_ERRNO_NOTSUP` in wasi-libc.
const ENOTSUP: i32 = 58;

#[unsafe(no_mangle)]
pub extern "C" fn pthread_create(_t: *mut u8, _attr: *const u8, _f: *const u8, _arg: *mut u8) -> i32 {
    ENOTSUP
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_detach(_t: usize) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_attr_init(_attr: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_attr_destroy(_attr: *mut u8) -> i32 {
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn pthread_attr_setstacksize(_attr: *mut u8, _size: usize) -> i32 {
    0
}
