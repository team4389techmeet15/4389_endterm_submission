//! The included Helios of the mobile app (Proposal DA-122, docs/design/mobile.md, section 8).
//!
//! It runs Helios 0.12.1, the version the desktop bundles, in the app's process, for Sepolia,
//! as the desktop helper host runs the helios program (cmd/helperhost/helios.go):
//!
//! - Its execution and consensus servers are the app's two relay sessions on 127.0.0.1, so
//!   every request it makes goes through the app's egress: one journal, and Tor when it is on.
//!   Any other server address is refused.
//! - It starts from its cached checkpoint, or else from the checkpoint the app checked, and
//!   never loads an external fallback list.
//! - Its JSON-RPC answers on 127.0.0.1 with a port the system picks. It is ready only while it
//!   answers eth_blockNumber, which it does only while in sync.
//!
//! The C interface is in include/al_native.h. Nothing here logs.

use std::ffi::{c_char, CStr};
use std::net::{Ipv4Addr, SocketAddr, TcpListener};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU16, AtomicU8, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use alloy::primitives::B256;
use helios_ethereum::config::networks::Network;
use helios_ethereum::database::FileDB;
use helios_ethereum::{EthereumClient, EthereumClientBuilder};

const STATE_OFF: u8 = 0;
const STATE_STARTING: u8 = 1;
const STATE_READY: u8 = 2;
const STATE_FAILED: u8 = 3;

/// How often a running Helios is asked for its block number.
const HEALTH_EVERY: Duration = Duration::from_secs(10);

struct Status {
    state: AtomicU8,
    port: AtomicU16,
}

struct Engine {
    runtime: tokio::runtime::Runtime,
    status: Arc<Status>,
    client: Arc<Mutex<Option<EthereumClient>>>,
}

static ENGINE: Mutex<Option<Engine>> = Mutex::new(None);

/// Starts Helios. See include/al_native.h.
///
/// # Safety
/// Every argument is a NUL-terminated string or null.
#[no_mangle]
pub unsafe extern "C" fn al_helios_start(
    data_dir: *const c_char,
    execution_rpc: *const c_char,
    consensus_rpc: *const c_char,
    checkpoint: *const c_char,
) -> i32 {
    let (Some(data_dir), Some(execution), Some(consensus), Some(checkpoint)) =
        (text(data_dir), text(execution_rpc), text(consensus_rpc), text(checkpoint))
    else {
        return -1;
    };
    let data_dir = PathBuf::from(data_dir);
    if !data_dir.is_absolute() || !loopback_url(&execution) || !loopback_url(&consensus) {
        return -1;
    }
    let checkpoint = match checkpoint.as_str() {
        "" => None,
        c => match parse_checkpoint(c) {
            Some(b) => Some(b),
            None => return -1,
        },
    };
    let mut engine = ENGINE.lock().unwrap_or_else(|e| e.into_inner());
    if let Some(e) = engine.as_ref() {
        if e.status.state.load(Ordering::Acquire) != STATE_FAILED {
            return -2;
        }
    }
    if let Some(old) = engine.take() {
        old.runtime.shutdown_background();
    }
    let Some(port) = free_port() else { return -3 };
    let runtime = match tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .thread_name("helios")
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(_) => return -3,
    };
    let status = Arc::new(Status { state: AtomicU8::new(STATE_STARTING), port: AtomicU16::new(0) });
    let client = Arc::new(Mutex::new(None));
    let (st, slot) = (status.clone(), client.clone());
    runtime.spawn(async move {
        if run(data_dir, execution, consensus, checkpoint, port, st.clone(), slot).await.is_err() {
            st.port.store(0, Ordering::Release);
            st.state.store(STATE_FAILED, Ordering::Release);
        }
    });
    *engine = Some(Engine { runtime, status, client });
    0
}

/// Reports the state and, while ready, the RPC port. See include/al_native.h.
///
/// # Safety
/// `port` is a valid pointer or null.
#[no_mangle]
pub unsafe extern "C" fn al_helios_status(port: *mut u16) -> i32 {
    let engine = ENGINE.lock().unwrap_or_else(|e| e.into_inner());
    let (state, p) = match engine.as_ref() {
        Some(e) => (e.status.state.load(Ordering::Acquire), e.status.port.load(Ordering::Acquire)),
        None => (STATE_OFF, 0),
    };
    if !port.is_null() {
        *port = if state == STATE_READY { p } else { 0 };
    }
    i32::from(state)
}

/// Stops Helios. See include/al_native.h.
#[no_mangle]
pub extern "C" fn al_helios_stop() {
    let old = ENGINE.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(e) = old {
        let client = e.client.lock().unwrap_or_else(|e| e.into_inner()).take();
        if let Some(client) = client {
            let _ = e.runtime.block_on(async {
                tokio::time::timeout(Duration::from_secs(3), client.shutdown()).await
            });
        }
        e.runtime.shutdown_background();
    }
}

unsafe fn text(p: *const c_char) -> Option<String> {
    if p.is_null() {
        return None;
    }
    CStr::from_ptr(p).to_str().ok().map(str::to_owned)
}

/// loopback_url accepts only http://127.0.0.1:<port>/<path>: the app's relay.
fn loopback_url(raw: &str) -> bool {
    let Some(rest) = raw.strip_prefix("http://127.0.0.1:") else { return false };
    let (port, path) = rest.split_once('/').unwrap_or((rest, ""));
    port.parse::<u16>().map(|p| p != 0).unwrap_or(false)
        && !path.is_empty()
        && path.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'/' || c == b'-' || c == b'_')
}

fn parse_checkpoint(c: &str) -> Option<B256> {
    let hex = c.strip_prefix("0x")?;
    if hex.len() != 64 || !hex.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    hex.parse().ok()
}

/// free_port picks a loopback port for Helios's RPC. Helios binds it itself, so another
/// process could take it in between; Helios then fails to start, and the app restarts it.
fn free_port() -> Option<u16> {
    let l = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).ok()?;
    l.local_addr().ok().map(|a| a.port())
}

struct Failed;

async fn run(
    data_dir: PathBuf,
    execution: String,
    consensus: String,
    checkpoint: Option<B256>,
    port: u16,
    status: Arc<Status>,
    slot: Arc<Mutex<Option<EthereumClient>>>,
) -> Result<(), Failed> {
    let mut builder = EthereumClientBuilder::<FileDB>::new()
        .network(Network::Sepolia)
        .consensus_rpc(consensus.as_str())
        .map_err(|_| Failed)?
        .execution_rpc(execution.as_str())
        .map_err(|_| Failed)?
        .rpc_address(SocketAddr::from((Ipv4Addr::LOCALHOST, port)))
        .data_dir(data_dir);
    if let Some(c) = checkpoint {
        builder = builder.checkpoint(c);
    }
    let client = builder.build().map_err(|_| Failed)?;
    client.wait_synced().await.map_err(|_| Failed)?;
    status.port.store(port, Ordering::Release);
    status.state.store(STATE_READY, Ordering::Release);
    let probe = client.clone();
    *slot.lock().unwrap_or_else(|e| e.into_inner()) = Some(client);
    loop {
        tokio::time::sleep(HEALTH_EVERY).await;
        let state = if probe.get_block_number().await.is_ok() { STATE_READY } else { STATE_STARTING };
        status.state.store(state, Ordering::Release);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_the_relay_is_a_server() {
        assert!(loopback_url("http://127.0.0.1:42872/h/0123456789abcdef0123456789abcdef"));
        assert!(!loopback_url("https://127.0.0.1:42872/h/x"));
        assert!(!loopback_url("http://127.0.0.1.evil.org:42872/h/x"));
        assert!(!loopback_url("http://10.0.0.1:42872/h/x"));
        assert!(!loopback_url("http://127.0.0.1:42872/"));
        assert!(!loopback_url("http://127.0.0.1:0/h/x"));
        assert!(!loopback_url("http://127.0.0.1:42872/h/x?y=1"));
        assert!(!loopback_url("http://127.0.0.1:42872/h/x@a.org"));
    }

    #[test]
    fn checkpoints() {
        assert!(parse_checkpoint(&format!("0x{}", "ab".repeat(32))).is_some());
        assert!(parse_checkpoint(&"ab".repeat(32)).is_none());
        assert!(parse_checkpoint("0x1234").is_none());
    }
}
