//! The included Tor of the mobile app (Proposal DA-119, docs/design/mobile.md, section 3).
//!
//! It runs Arti in the app's process and serves a SOCKS5 port on 127.0.0.1, so the Go core's
//! egress code (internal/egress) uses it exactly as it uses the bundled tor on desktop:
//!
//! - The port takes only RFC 1929 user name and password authentication, which is the only
//!   method internal/egress offers.
//! - Streams with the same SOCKS user name share circuits, and streams with different names
//!   never do, as with tor's IsolateSOCKSAuth. internal/egress puts the purpose and the
//!   operation in the user name (torIsolationUsername), and a fresh random name on every
//!   broadcast.
//! - Host names are resolved by the exit, never on the phone.
//!
//! The C interface is in include/al_native.h. Nothing here logs.

use std::collections::HashMap;
use std::ffi::{c_char, CStr};
use std::net::{Ipv4Addr, Ipv6Addr};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU16, AtomicU8, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use arti_client::config::TorClientConfigBuilder;
use arti_client::{IsolationToken, StreamPrefs, TorClient};
use futures::StreamExt;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tor_rtcompat::PreferredRuntime;

const STATE_OFF: u8 = 0;
const STATE_STARTING: u8 = 1;
const STATE_READY: u8 = 2;
const STATE_FAILED: u8 = 3;

/// How long a client has to finish the SOCKS5 handshake.
const HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(10);
/// How long a CONNECT may take through Tor.
const CONNECT_TIMEOUT: Duration = Duration::from_secs(60);
/// The most isolation groups kept. When full, the map starts over: a name seen again then
/// gets a new circuit, which never joins two names on one circuit.
const MAX_ISOLATION_GROUPS: usize = 4096;
/// The most SOCKS5 connections served at once.
const MAX_CONNECTIONS: usize = 256;

const SOCKS_VERSION: u8 = 0x05;
const AUTH_USER_PASS: u8 = 0x02;
const AUTH_NONE_ACCEPTABLE: u8 = 0xff;
const USER_PASS_VERSION: u8 = 0x01;
const CMD_CONNECT: u8 = 0x01;
const ATYP_IPV4: u8 = 0x01;
const ATYP_DOMAIN: u8 = 0x03;
const ATYP_IPV6: u8 = 0x04;
const REP_OK: u8 = 0x00;
const REP_FAILURE: u8 = 0x01;
const REP_HOST_UNREACHABLE: u8 = 0x04;
const REP_TTL_EXPIRED: u8 = 0x06;
const REP_CMD_UNSUPPORTED: u8 = 0x07;
const REP_ATYP_UNSUPPORTED: u8 = 0x08;

/// What the C interface reads while Tor runs.
struct Status {
    state: AtomicU8,
    port: AtomicU16,
    percent: AtomicU8,
}

struct Engine {
    runtime: tokio::runtime::Runtime,
    status: Arc<Status>,
}

static ENGINE: Mutex<Option<Engine>> = Mutex::new(None);

/// Starts Tor. See include/al_native.h.
///
/// # Safety
/// `state_dir` and `cache_dir` are NUL-terminated strings or null.
#[no_mangle]
pub unsafe extern "C" fn al_arti_start(state_dir: *const c_char, cache_dir: *const c_char) -> i32 {
    let (Some(state_dir), Some(cache_dir)) = (folder(state_dir), folder(cache_dir)) else {
        return -1;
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
    let runtime = match tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .thread_name("arti")
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(_) => return -3,
    };
    let status = Arc::new(Status {
        state: AtomicU8::new(STATE_STARTING),
        port: AtomicU16::new(0),
        percent: AtomicU8::new(0),
    });
    let st = status.clone();
    runtime.spawn(async move {
        if run(state_dir, cache_dir, st.clone()).await.is_err() {
            st.state.store(STATE_FAILED, Ordering::Release);
        }
    });
    *engine = Some(Engine { runtime, status });
    0
}

/// Reports the port, the progress and the state. See include/al_native.h.
///
/// # Safety
/// `port` and `percent` are valid pointers or null.
#[no_mangle]
pub unsafe extern "C" fn al_arti_status(port: *mut u16, percent: *mut u8) -> i32 {
    let engine = ENGINE.lock().unwrap_or_else(|e| e.into_inner());
    let (state, p, pct) = match engine.as_ref() {
        Some(e) => (
            e.status.state.load(Ordering::Acquire),
            e.status.port.load(Ordering::Acquire),
            e.status.percent.load(Ordering::Acquire),
        ),
        None => (STATE_OFF, 0, 0),
    };
    if !port.is_null() {
        *port = p;
    }
    if !percent.is_null() {
        *percent = pct;
    }
    i32::from(state)
}

/// Stops Tor. See include/al_native.h.
#[no_mangle]
pub extern "C" fn al_arti_stop() {
    let old = ENGINE.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(e) = old {
        e.runtime.shutdown_background();
    }
}

unsafe fn folder(p: *const c_char) -> Option<PathBuf> {
    if p.is_null() {
        return None;
    }
    let s = CStr::from_ptr(p).to_str().ok()?;
    let path = PathBuf::from(s);
    if !path.is_absolute() {
        return None;
    }
    Some(path)
}

struct Failed;

async fn run(state_dir: PathBuf, cache_dir: PathBuf, status: Arc<Status>) -> Result<(), Failed> {
    let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).await.map_err(|_| Failed)?;
    let port = listener.local_addr().map_err(|_| Failed)?.port();

    let config = TorClientConfigBuilder::from_directories(state_dir, cache_dir)
        .build()
        .map_err(|_| Failed)?;
    let runtime = PreferredRuntime::current().map_err(|_| Failed)?;
    let client = TorClient::with_runtime(runtime)
        .config(config)
        .create_unbootstrapped()
        .map_err(|_| Failed)?;

    let mut events = client.bootstrap_events();
    let st = status.clone();
    tokio::spawn(async move {
        while let Some(ev) = events.next().await {
            let pct = (ev.as_frac().clamp(0.0, 1.0) * 100.0) as u8;
            st.percent.store(pct, Ordering::Release);
        }
    });
    client.bootstrap().await.map_err(|_| Failed)?;
    status.percent.store(100, Ordering::Release);
    status.port.store(port, Ordering::Release);
    status.state.store(STATE_READY, Ordering::Release);

    let groups = Arc::new(Mutex::new(HashMap::<Vec<u8>, IsolationToken>::new()));
    let slots = Arc::new(tokio::sync::Semaphore::new(MAX_CONNECTIONS));
    loop {
        let (conn, _) = listener.accept().await.map_err(|_| Failed)?;
        let Ok(permit) = slots.clone().try_acquire_owned() else {
            drop(conn);
            continue;
        };
        let client = client.clone();
        let groups = groups.clone();
        tokio::spawn(async move {
            let _ = serve(conn, &client, &groups).await;
            drop(permit);
        });
    }
}

/// The target of a CONNECT.
enum Target {
    Ip(std::net::IpAddr, u16),
    Host(String, u16),
}

async fn serve(
    mut conn: TcpStream,
    client: &TorClient<PreferredRuntime>,
    groups: &Mutex<HashMap<Vec<u8>, IsolationToken>>,
) -> std::io::Result<()> {
    let (user, target) = match tokio::time::timeout(HANDSHAKE_TIMEOUT, handshake(&mut conn)).await {
        Ok(Ok(Some(v))) => v,
        _ => return Ok(()),
    };
    let token = {
        let mut g = groups.lock().unwrap_or_else(|e| e.into_inner());
        if g.len() >= MAX_ISOLATION_GROUPS && !g.contains_key(&user) {
            g.clear();
        }
        *g.entry(user).or_insert_with(IsolationToken::new)
    };
    let mut prefs = StreamPrefs::new();
    prefs.set_isolation(token);
    let connect = async {
        match target {
            Target::Ip(ip, port) => client.connect_with_prefs((ip.to_string(), port), &prefs).await,
            Target::Host(host, port) => client.connect_with_prefs((host, port), &prefs).await,
        }
    };
    let mut stream = match tokio::time::timeout(CONNECT_TIMEOUT, connect).await {
        Ok(Ok(s)) => s,
        Ok(Err(_)) => return reply(&mut conn, REP_HOST_UNREACHABLE).await,
        Err(_) => return reply(&mut conn, REP_TTL_EXPIRED).await,
    };
    reply(&mut conn, REP_OK).await?;
    tokio::io::copy_bidirectional(&mut conn, &mut stream).await?;
    Ok(())
}

/// Reads the SOCKS5 greeting, the user name and password, and the CONNECT request. It
/// answers a refused request itself and returns None.
async fn handshake(conn: &mut TcpStream) -> std::io::Result<Option<(Vec<u8>, Target)>> {
    let mut head = [0u8; 2];
    conn.read_exact(&mut head).await?;
    if head[0] != SOCKS_VERSION || head[1] == 0 {
        return Ok(None);
    }
    let mut methods = vec![0u8; usize::from(head[1])];
    conn.read_exact(&mut methods).await?;
    if !methods.contains(&AUTH_USER_PASS) {
        conn.write_all(&[SOCKS_VERSION, AUTH_NONE_ACCEPTABLE]).await?;
        return Ok(None);
    }
    conn.write_all(&[SOCKS_VERSION, AUTH_USER_PASS]).await?;

    let mut ver = [0u8; 2];
    conn.read_exact(&mut ver).await?;
    if ver[0] != USER_PASS_VERSION || ver[1] == 0 {
        conn.write_all(&[USER_PASS_VERSION, 0x01]).await?;
        return Ok(None);
    }
    let mut user = vec![0u8; usize::from(ver[1])];
    conn.read_exact(&mut user).await?;
    let mut plen = [0u8; 1];
    conn.read_exact(&mut plen).await?;
    let mut pass = vec![0u8; usize::from(plen[0])];
    conn.read_exact(&mut pass).await?;
    // The password is not checked: it isolates nothing, as with tor's IsolateSOCKSAuth
    // when only the user name differs.
    conn.write_all(&[USER_PASS_VERSION, 0x00]).await?;

    let mut req = [0u8; 4];
    conn.read_exact(&mut req).await?;
    if req[0] != SOCKS_VERSION || req[2] != 0 {
        reply(conn, REP_FAILURE).await?;
        return Ok(None);
    }
    if req[1] != CMD_CONNECT {
        reply(conn, REP_CMD_UNSUPPORTED).await?;
        return Ok(None);
    }
    let target = match req[3] {
        ATYP_IPV4 => {
            let mut a = [0u8; 4];
            conn.read_exact(&mut a).await?;
            Target::Ip(Ipv4Addr::from(a).into(), read_port(conn).await?)
        }
        ATYP_IPV6 => {
            let mut a = [0u8; 16];
            conn.read_exact(&mut a).await?;
            Target::Ip(Ipv6Addr::from(a).into(), read_port(conn).await?)
        }
        ATYP_DOMAIN => {
            let mut n = [0u8; 1];
            conn.read_exact(&mut n).await?;
            let mut name = vec![0u8; usize::from(n[0])];
            conn.read_exact(&mut name).await?;
            let port = read_port(conn).await?;
            match String::from_utf8(name) {
                Ok(h) if !h.is_empty() => Target::Host(h, port),
                _ => {
                    reply(conn, REP_FAILURE).await?;
                    return Ok(None);
                }
            }
        }
        _ => {
            reply(conn, REP_ATYP_UNSUPPORTED).await?;
            return Ok(None);
        }
    };
    Ok(Some((user, target)))
}

async fn read_port(conn: &mut TcpStream) -> std::io::Result<u16> {
    let mut p = [0u8; 2];
    conn.read_exact(&mut p).await?;
    Ok(u16::from_be_bytes(p))
}

/// Sends a CONNECT reply with an empty IPv4 bound address.
async fn reply(conn: &mut TcpStream, code: u8) -> std::io::Result<()> {
    conn.write_all(&[SOCKS_VERSION, code, 0, ATYP_IPV4, 0, 0, 0, 0, 0, 0]).await
}

#[cfg(test)]
mod tests {
    use super::*;

    // The handshake takes exactly what internal/egress sends (socks5.go) and refuses a client
    // that offers no user name.
    #[tokio::test]
    async fn handshake_reads_user_and_domain() {
        let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).await.unwrap();
        let addr = listener.local_addr().unwrap();
        let server = tokio::spawn(async move {
            let (mut c, _) = listener.accept().await.unwrap();
            handshake(&mut c).await.unwrap()
        });
        let mut c = TcpStream::connect(addr).await.unwrap();
        c.write_all(&[5, 1, 2]).await.unwrap();
        let mut r = [0u8; 2];
        c.read_exact(&mut r).await.unwrap();
        assert_eq!(r, [5, 2]);
        c.write_all(&[1, 5, b'r', b'p', b'c', b'-', b'1', 1, b'x']).await.unwrap();
        c.read_exact(&mut r).await.unwrap();
        assert_eq!(r, [1, 0]);
        let mut req = vec![5, 1, 0, 3, 11];
        req.extend_from_slice(b"example.org");
        req.extend_from_slice(&443u16.to_be_bytes());
        c.write_all(&req).await.unwrap();
        let (user, target) = server.await.unwrap().unwrap();
        assert_eq!(user, b"rpc-1");
        assert!(matches!(target, Target::Host(h, 443) if h == "example.org"));
    }

    #[tokio::test]
    async fn handshake_refuses_no_auth() {
        let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).await.unwrap();
        let addr = listener.local_addr().unwrap();
        let server = tokio::spawn(async move {
            let (mut c, _) = listener.accept().await.unwrap();
            handshake(&mut c).await.unwrap()
        });
        let mut c = TcpStream::connect(addr).await.unwrap();
        c.write_all(&[5, 1, 0]).await.unwrap();
        let mut r = [0u8; 2];
        c.read_exact(&mut r).await.unwrap();
        assert_eq!(r, [5, 0xff]);
        assert!(server.await.unwrap().is_none());
    }
}
