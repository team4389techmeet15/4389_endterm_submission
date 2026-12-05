//! The included privacy detector of the mobile app (Proposal DA-123, docs/design/mobile.md, section 8).
//!
//! It runs the desktop helper's pinned model, ReDefiNER 0.8B with the pinned policy, and answers the desktop
//! helper's protocol (scripts/detector/server.py) on 127.0.0.1, so the app's client (internal/privacy/detect) and
//! everything after it are unchanged:
//!
//! - POST /v1/challenge and /v1/detect, JSON, HTTP/1.1; every reply carries an HMAC-SHA256 under the session key,
//!   and a detect request is taken only with a fresh server nonce and its HMAC;
//! - the helper reports the pinned model and policy, and is ready only once the model is loaded.
//!
//! The model is split by scripts/detector/export_mobile.py: the Qwen3.5 backbone runs in llama.cpp, and the span
//! head runs here. The policy never changes, so its prefix is given as precomputed input embeddings, run once, and
//! its state restored before each query. The extraction follows redefiner 1.0.11 (api.py extract, windows.py,
//! model.py predict). Offsets are code points, as in Python. Nothing here logs text.

use std::collections::HashMap;
use std::ffi::{c_char, CStr, CString};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{Ipv4Addr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU16, AtomicU8, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use hmac::{Hmac, Mac};
use llama_cpp_sys_2 as ll;
use sha2::{Digest, Sha256};

const STATE_OFF: u8 = 0;
const STATE_STARTING: u8 = 1;
const STATE_READY: u8 = 2;
const STATE_FAILED: u8 = 3;

/// The largest request body, as the desktop helper.
const MAX_BODY: usize = 8 << 20;
/// How long a server nonce stays valid, as the desktop helper.
const NONCE_TTL: Duration = Duration::from_secs(30);
/// How long a connection may sit idle between requests.
const IDLE: Duration = Duration::from_secs(60);
/// CPU threads for the model: few, so detection never takes the whole phone.
const THREADS: i32 = 2;

struct Status {
    state: AtomicU8,
    port: AtomicU16,
    stop: AtomicBool,
}

static STATUS: Mutex<Option<Arc<Status>>> = Mutex::new(None);

/// Starts the detector. See include/al_native.h.
///
/// # Safety
/// `model_dir` and `key_hex` are NUL-terminated strings or null.
#[no_mangle]
pub unsafe extern "C" fn al_detector_start(model_dir: *const c_char, key_hex: *const c_char) -> i32 {
    let (Some(dir), Some(key)) = (text(model_dir), text(key_hex)) else { return -1 };
    let dir = PathBuf::from(dir);
    let Ok(key) = hex::decode(&key) else { return -1 };
    if !dir.is_absolute() || key.len() != 32 {
        return -1;
    }
    let mut slot = STATUS.lock().unwrap_or_else(|e| e.into_inner());
    if let Some(s) = slot.as_ref() {
        if s.state.load(Ordering::Acquire) != STATE_FAILED && !s.stop.load(Ordering::Acquire) {
            return -2;
        }
    }
    let Ok(listener) = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)) else { return -3 };
    let Ok(port) = listener.local_addr().map(|a| a.port()) else { return -3 };
    let status = Arc::new(Status { state: AtomicU8::new(STATE_STARTING), port: AtomicU16::new(port), stop: AtomicBool::new(false) });
    *slot = Some(status.clone());
    drop(slot);
    let server = Arc::new(Server { key, port, nonces: Mutex::new(HashMap::new()), engine: Mutex::new(None), status: status.clone() });
    let loader = server.clone();
    std::thread::Builder::new()
        .name("detector-load".into())
        .spawn(move || match Engine::load(&dir) {
            Ok(e) => {
                *loader.engine.lock().unwrap_or_else(|e| e.into_inner()) = Some(e);
                loader.status.state.store(STATE_READY, Ordering::Release);
            }
            Err(_) => loader.status.state.store(STATE_FAILED, Ordering::Release),
        })
        .ok();
    std::thread::Builder::new().name("detector-http".into()).spawn(move || serve(listener, server)).ok();
    0
}

/// Reports the state and the port. See include/al_native.h.
///
/// # Safety
/// `port` is a valid pointer or null.
#[no_mangle]
pub unsafe extern "C" fn al_detector_status(port: *mut u16) -> i32 {
    let slot = STATUS.lock().unwrap_or_else(|e| e.into_inner());
    let (state, p) = match slot.as_ref() {
        Some(s) if !s.stop.load(Ordering::Acquire) => (s.state.load(Ordering::Acquire), s.port.load(Ordering::Acquire)),
        _ => (STATE_OFF, 0),
    };
    if !port.is_null() {
        *port = if state == STATE_READY { p } else { 0 };
    }
    i32::from(state)
}

/// Stops the detector: it takes no new request and frees the model. See include/al_native.h.
#[no_mangle]
pub extern "C" fn al_detector_stop() {
    let old = STATUS.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(s) = old {
        s.stop.store(true, Ordering::Release);
        // Wake the accept loop so it sees the stop.
        let _ = TcpStream::connect((Ipv4Addr::LOCALHOST, s.port.load(Ordering::Acquire)));
    }
}

unsafe fn text(p: *const c_char) -> Option<String> {
    if p.is_null() {
        return None;
    }
    CStr::from_ptr(p).to_str().ok().map(str::to_owned)
}

// ---------------------------------------------------------------- HTTP and the protocol

struct Server {
    key: Vec<u8>,
    port: u16,
    nonces: Mutex<HashMap<String, Instant>>,
    engine: Mutex<Option<Engine>>,
    status: Arc<Status>,
}

fn serve(listener: TcpListener, server: Arc<Server>) {
    for conn in listener.incoming() {
        if server.status.stop.load(Ordering::Acquire) {
            break;
        }
        let Ok(conn) = conn else { continue };
        let s = server.clone();
        std::thread::Builder::new().name("detector-conn".into()).spawn(move || connection(conn, s)).ok();
    }
    // Dropping the engine frees the model.
    server.engine.lock().unwrap_or_else(|e| e.into_inner()).take();
}

fn connection(conn: TcpStream, server: Arc<Server>) {
    let _ = conn.set_read_timeout(Some(IDLE));
    let Ok(mut out) = conn.try_clone() else { return };
    let mut r = BufReader::new(conn);
    loop {
        if server.status.stop.load(Ordering::Acquire) {
            return;
        }
        let Some((path, host, ctype, len)) = read_head(&mut r) else { return };
        let host_ok = host == format!("127.0.0.1:{}", server.port);
        if len == 0 || len > MAX_BODY || !host_ok || !ctype.starts_with("application/json") {
            let _ = reply(&mut out, 400, r#"{"error":"bad request"}"#);
            return;
        }
        let mut body = vec![0u8; len];
        if r.read_exact(&mut body).is_err() {
            return;
        }
        let (code, json) = match serde_json::from_slice::<serde_json::Value>(&body) {
            Err(_) => (400, r#"{"error":"bad request"}"#.to_string()),
            Ok(req) => match path.as_str() {
                "/v1/challenge" => server.challenge(&req),
                "/v1/detect" => server.detect(&req),
                _ => (404, r#"{"error":"not found"}"#.to_string()),
            },
        };
        if reply(&mut out, code, &json).is_err() {
            return;
        }
    }
}

/// Reads one request head: its path, Host, Content-Type and Content-Length. Only POST is taken.
fn read_head(r: &mut BufReader<TcpStream>) -> Option<(String, String, String, usize)> {
    let mut line = String::new();
    if r.read_line(&mut line).ok()? == 0 || line.len() > 4096 {
        return None;
    }
    let mut parts = line.split_whitespace();
    if parts.next()? != "POST" {
        return None;
    }
    let path = parts.next()?.to_string();
    let (mut host, mut ctype, mut len) = (String::new(), String::new(), 0usize);
    for _ in 0..64 {
        line.clear();
        if r.read_line(&mut line).ok()? == 0 || line.len() > 8192 {
            return None;
        }
        let l = line.trim_end();
        if l.is_empty() {
            return Some((path, host, ctype, len));
        }
        let (k, v) = l.split_once(':')?;
        let v = v.trim();
        match k.trim().to_ascii_lowercase().as_str() {
            "host" => host = v.to_string(),
            "content-type" => ctype = v.to_string(),
            "content-length" => len = v.parse().ok()?,
            "transfer-encoding" => return None,
            _ => {}
        }
    }
    None
}

fn reply(out: &mut TcpStream, code: u16, body: &str) -> std::io::Result<()> {
    let reason = match code {
        200 => "OK",
        400 => "Bad Request",
        403 => "Forbidden",
        404 => "Not Found",
        _ => "Internal Server Error",
    };
    write!(
        out,
        "HTTP/1.1 {code} {reason}\r\nContent-Type: application/json\r\nCache-Control: no-store\r\nContent-Length: {}\r\n\r\n{body}",
        body.len()
    )?;
    out.flush()
}

impl Server {
    fn mac(&self, parts: &[&str]) -> String {
        let mut m = <Hmac<Sha256> as Mac>::new_from_slice(&self.key).expect("any key size");
        for p in parts {
            m.update(p.as_bytes());
            m.update(b"\n");
        }
        hex::encode(m.finalize().into_bytes())
    }

    fn new_nonce(&self) -> String {
        let mut raw = [0u8; 16];
        fill_random(&mut raw);
        let nonce = hex::encode(raw);
        let now = Instant::now();
        let mut n = self.nonces.lock().unwrap_or_else(|e| e.into_inner());
        n.retain(|_, t| *t > now);
        n.insert(nonce.clone(), now + NONCE_TTL);
        nonce
    }

    fn take_nonce(&self, nonce: &str) -> bool {
        let mut n = self.nonces.lock().unwrap_or_else(|e| e.into_inner());
        matches!(n.remove(nonce), Some(t) if t > Instant::now())
    }

    fn challenge(&self, req: &serde_json::Value) -> (u16, String) {
        let Some(client) = req.get("client_nonce").and_then(|v| v.as_str()).filter(|c| c.chars().count() == 32) else {
            return (400, r#"{"error":"bad request"}"#.into());
        };
        let ready = self.status.state.load(Ordering::Acquire) == STATE_READY;
        let server = self.new_nonce();
        let proof = self.mac(&["verity-detector/v1/helper", client, &server, MODEL, POLICY, if ready { "true" } else { "false" }]);
        let body = serde_json::json!({"server_nonce": server, "ready": ready, "model": MODEL, "policy": POLICY, "proof": proof});
        (200, body.to_string())
    }

    fn detect(&self, req: &serde_json::Value) -> (u16, String) {
        let field = |k: &str| req.get(k).and_then(|v| v.as_str());
        let (Some(nonce), Some(payload), Some(mac)) = (field("server_nonce"), field("payload"), field("mac")) else {
            return (400, r#"{"error":"bad request"}"#.into());
        };
        let want = self.mac(&["verity-detector/v1/request", nonce, &hex::encode(Sha256::digest(payload.as_bytes()))]);
        if !self.take_nonce(nonce) || !constant_eq(want.as_bytes(), mac.as_bytes()) {
            return (403, r#"{"error":"unauthenticated"}"#.into());
        }
        let Ok(texts) = serde_json::from_str::<Vec<String>>(payload) else {
            return (400, r#"{"error":"bad request"}"#.into());
        };
        let mut guard = self.engine.lock().unwrap_or_else(|e| e.into_inner());
        let Some(engine) = guard.as_mut() else { return (400, r#"{"error":"bad request"}"#.into()) };
        let Ok(found) = engine.extract(&texts) else { return (500, r#"{"error":"internal error"}"#.into()) };
        drop(guard);
        let results: Vec<Vec<serde_json::Value>> = found
            .into_iter()
            .map(|spans| {
                spans
                    .into_iter()
                    .map(|s| serde_json::json!({"start": s.start, "end": s.end, "label": s.label, "confidence": s.confidence}))
                    .collect()
            })
            .collect();
        let out = serde_json::json!({ "results": results }).to_string();
        let mac = self.mac(&["verity-detector/v1/result", nonce, &hex::encode(Sha256::digest(out.as_bytes()))]);
        (200, serde_json::json!({"payload": out, "mac": mac}).to_string())
    }
}

fn constant_eq(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0u8, |acc, (x, y)| acc | (x ^ y)) == 0
}

fn fill_random(buf: &mut [u8]) {
    getrandom::getrandom(buf).expect("the system random source");
}

// The model and policy the helper reports. The app's client refuses any other
// (internal/privacy/detect, ModelID, ModelRevision, PolicySHA256); Engine::load checks the
// exported files name the same.
const MODEL: &str = "jungroo-ai/redefiner-0.8b@54c7b831c1020ba1a6712f31dec8ff5ded7ee607";
const POLICY: &str = "be17281fbcc143eaa019fc848e84b91adbd49e381a9e28f916ef674ce48f3078";

// ---------------------------------------------------------------- the model

#[derive(serde::Deserialize)]
struct Meta {
    model: String,
    policy: String,
    types: Vec<String>,
    labels: HashMap<String, String>,
    query_head: Vec<i32>,
    query_mid: Vec<i32>,
    prefix_len: usize,
    max_query_tokens: usize,
    max_span_tokens: usize,
    width_rows: usize,
    d_span: usize,
    threshold: f32,
    none_bias: f32,
}

/// One found span, in code points of its text.
#[derive(Debug, Clone, PartialEq)]
pub struct Found {
    pub start: usize,
    pub end: usize,
    pub label: String,
    pub confidence: f64,
}

/// The span head: model.py SpanModel.start, end, width, span_mlp, exists, and the label keys.
struct Head {
    h: usize,
    d: usize,
    start_w: Vec<f32>,
    start_b: Vec<f32>,
    end_w: Vec<f32>,
    end_b: Vec<f32>,
    // span_mlp[0] (d, 3d): its start and end thirds are applied per token, its width third per width row.
    w1: Vec<f32>,
    b1: Vec<f32>,
    width_c: Vec<f32>,
    w2: Vec<f32>,
    b2: Vec<f32>,
    // exists(v) = exists_w·(W2 g + b2) + exists_b = u·g + c
    u: Vec<f32>,
    c: f32,
    keys: Vec<f32>,
    n_keys: usize,
}

pub struct Engine {
    model: *mut ll::llama_model,
    ctx: *mut ll::llama_context,
    vocab: *const ll::llama_vocab,
    meta: Meta,
    head: Head,
    prefix_state: Vec<u8>,
}

// The llama.cpp handles are used under the server's engine lock only.
unsafe impl Send for Engine {}

impl Drop for Engine {
    fn drop(&mut self) {
        unsafe {
            ll::llama_free(self.ctx);
            ll::llama_model_free(self.model);
        }
    }
}

#[derive(Debug)]
pub struct LoadError(pub &'static str);

unsafe extern "C" fn quiet(_: ll::ggml_log_level, _: *const c_char, _: *mut std::ffi::c_void) {}

impl Engine {
    /// Loads detector-backbone.gguf, detector-head.safetensors and detector-meta.json from dir.
    pub fn load(dir: &Path) -> Result<Engine, LoadError> {
        let meta: Meta = serde_json::from_slice(&std::fs::read(dir.join("detector-meta.json")).map_err(|_| LoadError("meta"))?)
            .map_err(|_| LoadError("meta"))?;
        if meta.model != MODEL || meta.policy != POLICY {
            return Err(LoadError("pinned model"));
        }
        let tensors = read_safetensors(&dir.join("detector-head.safetensors")).ok_or(LoadError("head"))?;
        let head = Head::new(&tensors, &meta).ok_or(LoadError("head"))?;
        let prefix = tensors.get("prefix_embd").ok_or(LoadError("head"))?;
        if prefix.1 != vec![meta.prefix_len, head.h] {
            return Err(LoadError("head"));
        }
        let path = CString::new(dir.join("detector-backbone.gguf").to_str().ok_or(LoadError("path"))?).map_err(|_| LoadError("path"))?;
        unsafe {
            if !cfg!(test) {
                ll::llama_log_set(Some(quiet), std::ptr::null_mut());
            }
            ll::llama_backend_init();
            let mp = ll::llama_model_default_params();
            let model = ll::llama_model_load_from_file(path.as_ptr(), mp);
            if model.is_null() {
                return Err(LoadError("backbone"));
            }
            if ll::llama_model_n_embd(model) as usize != head.h {
                ll::llama_model_free(model);
                return Err(LoadError("backbone"));
            }
            let n_ctx = meta.prefix_len + meta.query_head.len() + meta.query_mid.len() + 2 * meta.max_query_tokens + 8;
            let mut cp = ll::llama_context_default_params();
            cp.n_ctx = n_ctx as u32;
            cp.n_batch = n_ctx as u32;
            cp.n_ubatch = n_ctx as u32;
            cp.n_seq_max = 1;
            cp.n_threads = THREADS;
            cp.n_threads_batch = THREADS;
            cp.embeddings = true;
            cp.pooling_type = ll::LLAMA_POOLING_TYPE_NONE;
            cp.no_perf = true;
            let ctx = ll::llama_init_from_model(model, cp);
            if ctx.is_null() {
                ll::llama_model_free(model);
                return Err(LoadError("context"));
            }
            let vocab = ll::llama_model_get_vocab(model);
            let mut e = Engine { model, ctx, vocab, meta, head, prefix_state: Vec::new() };
            e.run_prefix(&prefix.0)?;
            Ok(e)
        }
    }

    /// Runs the policy prefix from its input embeddings, and keeps the state it leaves.
    fn run_prefix(&mut self, embd: &[f32]) -> Result<(), LoadError> {
        let h = self.head.h;
        unsafe {
            ll::llama_memory_clear(ll::llama_get_memory(self.ctx), true);
            let b = ll::llama_batch_ext_init(self.ctx);
            for p in 0..self.meta.prefix_len {
                let row = ll::llama_embd { data: embd[p * h..].as_ptr(), n_rows: 1, n_embd: h };
                let i = ll::llama_batch_ext_add_embd(b, 0, row);
                // M-RoPE text position: [p, p, p, 0].
                let pos = [p as i32, p as i32, p as i32, 0];
                if i < 0 || !ll::llama_batch_ext_set_pos(b, i, pos.as_ptr()) {
                    ll::llama_batch_ext_free(b);
                    return Err(LoadError("prefix"));
                }
            }
            let rc = ll::llama_process(self.ctx, ll::LLAMA_PROCESS_TYPE_DECODE, b);
            ll::llama_batch_ext_free(b);
            if rc != 0 {
                return Err(LoadError("prefix"));
            }
            let size = ll::llama_state_seq_get_size(self.ctx, 0);
            self.prefix_state = vec![0u8; size];
            if ll::llama_state_seq_get_data(self.ctx, self.prefix_state.as_mut_ptr(), size, 0) != size {
                return Err(LoadError("prefix"));
            }
        }
        Ok(())
    }

    /// The final states of the second copy of a query's tokens, run after the prefix.
    fn query_states(&mut self, ids: &[i32], q2_start: usize) -> Result<Vec<f32>, ()> {
        let h = self.head.h;
        unsafe {
            ll::llama_memory_clear(ll::llama_get_memory(self.ctx), true);
            let n = self.prefix_state.len();
            if ll::llama_state_seq_set_data(self.ctx, self.prefix_state.as_ptr(), n, 0) != n {
                return Err(());
            }
            let b = ll::llama_batch_ext_init(self.ctx);
            for (k, &id) in ids.iter().enumerate() {
                let i = ll::llama_batch_ext_add_token(b, 0, id);
                let pos = (self.meta.prefix_len + k) as i32;
                if i < 0 || !ll::llama_batch_ext_set_pos(b, i, &pos) || !ll::llama_batch_ext_set_output_embd(b, i, k >= q2_start) {
                    ll::llama_batch_ext_free(b);
                    return Err(());
                }
            }
            let rc = ll::llama_process(self.ctx, ll::LLAMA_PROCESS_TYPE_DECODE, b);
            ll::llama_batch_ext_free(b);
            if rc != 0 {
                return Err(());
            }
            let mut out = Vec::with_capacity((ids.len() - q2_start) * h);
            for k in q2_start..ids.len() {
                let p = ll::llama_get_embeddings_ith(self.ctx, k as i32);
                if p.is_null() {
                    return Err(());
                }
                out.extend_from_slice(std::slice::from_raw_parts(p, h));
            }
            Ok(out)
        }
    }

    /// Token ids of text and the code-point span of each token: rulebook.py Encoder.tokens.
    pub fn tokens(&self, text: &str) -> (Vec<i32>, Vec<(usize, usize)>) {
        if text.is_empty() {
            return (Vec::new(), Vec::new());
        }
        let ids = unsafe {
            let n = text.len() as i32 + 8;
            let mut ids = vec![0i32; n as usize];
            let got = ll::llama_tokenize(self.vocab, text.as_ptr() as *const c_char, text.len() as i32, ids.as_mut_ptr(), n, false, false);
            if got < 0 {
                return (Vec::new(), Vec::new());
            }
            ids.truncate(got as usize);
            ids
        };
        // Byte offsets from each token's bytes, then code points.
        let mut bytes_at = Vec::with_capacity(ids.len());
        let mut b = 0usize;
        for &id in &ids {
            let end = (b + self.piece(id).len()).min(text.len());
            bytes_at.push((b, end));
            b = end;
        }
        let mut cp_of_byte = vec![0usize; text.len() + 1];
        let mut cp = 0;
        for (i, ch) in text.char_indices() {
            for j in i..i + ch.len_utf8() {
                cp_of_byte[j] = cp;
            }
            cp += 1;
        }
        cp_of_byte[text.len()] = cp;
        // A token that ends inside a character ends after that character, as Hugging Face's
        // byte-level offsets do.
        let char_end = |b: usize| -> usize {
            if b >= text.len() {
                cp
            } else if text.is_char_boundary(b) {
                cp_of_byte[b]
            } else {
                cp_of_byte[b] + 1
            }
        };
        let offs = bytes_at.iter().map(|&(s, e)| (cp_of_byte[s.min(text.len())], char_end(e))).collect();
        (ids, offs)
    }

    fn piece(&self, id: i32) -> Vec<u8> {
        let mut buf = vec![0u8; 64];
        unsafe {
            let mut n = ll::llama_token_to_piece(self.vocab, id, buf.as_mut_ptr() as *mut c_char, buf.len() as i32, 0, false);
            if n < 0 {
                buf.resize((-n) as usize, 0);
                n = ll::llama_token_to_piece(self.vocab, id, buf.as_mut_ptr() as *mut c_char, buf.len() as i32, 0, false);
            }
            buf.truncate(n.max(0) as usize);
        }
        buf
    }

    /// api.py Tagger.extract with the helper's settings.
    pub fn extract(&mut self, texts: &[String]) -> Result<Vec<Vec<Found>>, ()> {
        let max_q = self.meta.max_query_tokens;
        let mut out = Vec::with_capacity(texts.len());
        for text in texts {
            let chars: Vec<char> = text.chars().collect();
            let (ids, offs) = self.tokens(text);
            let mut found: Vec<(usize, f32, usize, usize, usize)> = Vec::new();
            if !ids.is_empty() {
                for (s, e) in text_windows(&chars, &offs, max_q) {
                    let (wids, woffs, c0) =
                        if (s, e) == (0, ids.len()) { (ids.clone(), offs.clone(), 0) } else { self.window_query(&chars, &offs, s, e) };
                    let wtext: Vec<char> = chars[c0..].to_vec();
                    let mut q = self.meta.query_head.clone();
                    q.extend_from_slice(&wids);
                    q.extend_from_slice(&self.meta.query_mid);
                    let q2 = q.len();
                    q.extend_from_slice(&wids);
                    let states = self.query_states(&q, q2)?;
                    let n = woffs.len();
                    for (ts, te, k, conf) in self.predict(&states, n) {
                        let (cs, ce) = char_span(&wtext, &woffs, ts, te);
                        if ce <= cs {
                            continue;
                        }
                        found.push((edge_distance(ts, te, n, s == 0, e == ids.len()), conf, c0 + cs, c0 + ce, k));
                    }
                }
            }
            found.sort_by(|a, b| b.0.cmp(&a.0).then(b.1.partial_cmp(&a.1).unwrap_or(std::cmp::Ordering::Equal)));
            let mut kept: Vec<(usize, usize, usize, f32)> = Vec::new();
            for (_, conf, cs, ce, k) in found {
                if kept.iter().all(|&(a, b, _, _)| ce <= a || cs >= b) {
                    kept.push((cs, ce, k, conf));
                }
            }
            kept.sort_by_key(|x| (x.0, x.1));
            let mut spans = Vec::new();
            for (cs, ce, k, conf) in kept {
                if let Some(label) = self.meta.labels.get(&self.meta.types[k]) {
                    spans.push(Found { start: cs, end: ce, label: label.clone(), confidence: (conf as f64 * 1000.0).round() / 1000.0 });
                }
            }
            out.push(spans);
        }
        Ok(out)
    }

    /// api.py Tagger._window_query: the window's tokens, tokenized on their own, shrunk until they fit.
    fn window_query(&self, chars: &[char], offs: &[(usize, usize)], s: usize, mut e: usize) -> (Vec<i32>, Vec<(usize, usize)>, usize) {
        let max_q = self.meta.max_query_tokens;
        loop {
            let (c0, c1) = (offs[s].0, offs[e - 1].1);
            let sub: String = chars[c0..c1].iter().collect();
            let (mut ids, mut w) = self.tokens(&sub);
            if ids.len() <= max_q || e - s <= 1 {
                ids.truncate(max_q);
                w.truncate(max_q);
                return (ids, w, c0);
            }
            e -= 1;
        }
    }

    /// model.py SpanModel.predict over the states h (n tokens): (first, last, type, confidence), best first.
    fn predict(&self, h: &[f32], n: usize) -> Vec<(usize, usize, usize, f32)> {
        let hd = &self.head;
        let hs = linear(h, n, &hd.start_w, &hd.start_b, hd.h, hd.d, 0);
        let he = linear(h, n, &hd.end_w, &hd.end_b, hd.h, hd.d, 0);
        // The first layer's start and end thirds, once per token.
        let a = linear(&hs, n, &hd.w1, &[], 3 * hd.d, hd.d, 0);
        let bm = linear(&he, n, &hd.w1, &[], 3 * hd.d, hd.d, hd.d);
        let maxw = self.meta.max_span_tokens;
        let mut cand: Vec<(f32, usize, usize, Vec<f32>)> = Vec::new();
        let mut g = vec![0f32; hd.d];
        for s in 0..n {
            for e in s..(s + maxw).min(n) {
                let w = (e - s).min(self.meta.width_rows - 1);
                let wc = &hd.width_c[w * hd.d..(w + 1) * hd.d];
                let mut logit = hd.c;
                for j in 0..hd.d {
                    g[j] = gelu(a[s * hd.d + j] + bm[e * hd.d + j] + wc[j] + hd.b1[j]);
                    logit += hd.u[j] * g[j];
                }
                let p = sigmoid(logit);
                if p > self.meta.threshold {
                    cand.push((p, s, e, g.clone()));
                }
            }
        }
        cand.sort_by(|x, y| y.0.partial_cmp(&x.0).unwrap_or(std::cmp::Ordering::Equal));
        let n_types = hd.n_keys - 1;
        let scale = 1.0 / (hd.d as f32).sqrt();
        let mut taken: Vec<(usize, usize)> = Vec::new();
        let mut out = Vec::new();
        for (p, s, e, g) in cand {
            if taken.iter().any(|&(a, b)| !(e < a || s > b)) {
                continue;
            }
            let mut v = hd.b2.clone();
            for (i, vi) in v.iter_mut().enumerate() {
                *vi += hd.w2[i * hd.d..(i + 1) * hd.d].iter().zip(&g).map(|(x, y)| x * y).sum::<f32>();
            }
            let logits: Vec<f32> =
                (0..hd.n_keys).map(|k| hd.keys[k * hd.d..(k + 1) * hd.d].iter().zip(&v).map(|(x, y)| x * y).sum::<f32>() * scale).collect();
            let mx = logits.iter().cloned().fold(f32::MIN, f32::max);
            let z: f32 = logits.iter().map(|l| (l - mx).exp()).sum();
            let (mut best, mut best_v) = (0, f32::MIN);
            for (k, &l) in logits.iter().enumerate() {
                let l = if k == n_types { l - self.meta.none_bias } else { l };
                if l > best_v {
                    best_v = l;
                    best = k;
                }
            }
            if best == n_types {
                continue;
            }
            taken.push((s, e));
            out.push((s, e, best, p * ((logits[best] - mx).exp() / z)));
        }
        out
    }
}

impl Head {
    fn new(t: &HashMap<String, (Vec<f32>, Vec<usize>)>, meta: &Meta) -> Option<Head> {
        let get = |k: &str| t.get(k).map(|x| x.0.clone());
        let d = meta.d_span;
        let h = t.get("start.weight")?.1.get(1).copied()?;
        let w1 = get("span_mlp.0.weight")?;
        let width = get("width.weight")?;
        let rows = meta.width_rows;
        if w1.len() != d * 3 * d || width.len() != rows * d {
            return None;
        }
        let mut width_c = vec![0f32; rows * d];
        for w in 0..rows {
            for i in 0..d {
                let row = &w1[i * 3 * d + 2 * d..i * 3 * d + 3 * d];
                width_c[w * d + i] = row.iter().zip(&width[w * d..(w + 1) * d]).map(|(x, y)| x * y).sum();
            }
        }
        let w2 = get("span_mlp.2.weight")?;
        let b2 = get("span_mlp.2.bias")?;
        let ew = get("exists.weight")?;
        let eb = get("exists.bias")?[0];
        let mut u = vec![0f32; d];
        for i in 0..d {
            for (j, uj) in u.iter_mut().enumerate() {
                *uj += ew[i] * w2[i * d + j];
            }
        }
        let c = eb + ew.iter().zip(&b2).map(|(x, y)| x * y).sum::<f32>();
        let keys = get("label_keys")?;
        let n_keys = keys.len() / d;
        if n_keys != meta.types.len() + 1 {
            return None;
        }
        Some(Head {
            h,
            d,
            start_w: get("start.weight")?,
            start_b: get("start.bias")?,
            end_w: get("end.weight")?,
            end_b: get("end.bias")?,
            w1,
            b1: get("span_mlp.0.bias")?,
            width_c,
            w2,
            b2,
            u,
            c,
            keys,
            n_keys,
        })
    }
}

/// y = x W^T + b for x (n, in): W has rows of `stride` floats, of which columns col..col+in are used.
fn linear(x: &[f32], n: usize, w: &[f32], b: &[f32], stride: usize, out: usize, col: usize) -> Vec<f32> {
    let inp = x.len() / n.max(1);
    let mut y = vec![0f32; n * out];
    for r in 0..n {
        let xr = &x[r * inp..(r + 1) * inp];
        for o in 0..out {
            let wr = &w[o * stride + col..o * stride + col + inp];
            let acc: f32 = xr.iter().zip(wr).map(|(a, c)| a * c).sum();
            y[r * out + o] = acc + if b.is_empty() { 0.0 } else { b[o] };
        }
    }
    y
}

fn gelu(x: f32) -> f32 {
    0.5 * x * (1.0 + libm::erff(x / std::f32::consts::SQRT_2))
}

fn sigmoid(x: f32) -> f32 {
    1.0 / (1.0 + (-x).exp())
}

/// Python's str.isspace for one character.
fn py_space(c: char) -> bool {
    c.is_whitespace() || matches!(c, '\u{1c}'..='\u{1f}')
}

/// rulebook.py Encoder.char_span: tokens first..last of a query, without surrounding whitespace.
fn char_span(text: &[char], offs: &[(usize, usize)], first: usize, last: usize) -> (usize, usize) {
    let (mut s, mut e) = (offs[first].0, offs[last].1.min(text.len()));
    while s < e && py_space(text[s]) {
        s += 1;
    }
    while e > s && py_space(text[e - 1]) {
        e -= 1;
    }
    (s, e)
}

/// windows.py edge_distance.
fn edge_distance(start: usize, end: usize, n: usize, at_start: bool, at_end: bool) -> usize {
    let left = if at_start { n } else { start };
    let right = if at_end { n } else { n - 1 - end };
    left.min(right)
}

/// windows.py SENTENCE_END: punctuation and closing quotes or brackets at the end, or a newline anywhere.
fn sentence_end(tok: &[char]) -> bool {
    if tok.contains(&'\n') {
        return true;
    }
    let mut i = tok.len();
    while i > 0 && matches!(tok[i - 1], '\'' | '"' | ')' | ']') {
        i -= 1;
    }
    i > 0 && matches!(tok[i - 1], '.' | '!' | '?' | ';' | ':')
}

/// windows.py text_windows.
fn text_windows(chars: &[char], offs: &[(usize, usize)], w: usize) -> Vec<(usize, usize)> {
    let n = offs.len();
    if n <= w {
        return vec![(0, n)];
    }
    let mut out = Vec::new();
    let mut s = 0;
    loop {
        let mut e = (s + w).min(n);
        if e < n {
            let mut c = e - 1;
            while c > s + 3 * w / 4 {
                let (a, b) = offs[c];
                if sentence_end(&chars[a.min(chars.len())..b.min(chars.len())]) {
                    e = c + 1;
                    break;
                }
                c -= 1;
            }
        }
        out.push((s, e));
        if e >= n {
            return out;
        }
        s = e.saturating_sub(w / 8).max(s + 1);
    }
}

/// Reads a float32 safetensors file: name to (data, shape).
fn read_safetensors(path: &Path) -> Option<HashMap<String, (Vec<f32>, Vec<usize>)>> {
    let mut f = std::fs::File::open(path).ok()?;
    let mut n = [0u8; 8];
    f.read_exact(&mut n).ok()?;
    let hlen = u64::from_le_bytes(n) as usize;
    if hlen > 1 << 20 {
        return None;
    }
    let mut hdr = vec![0u8; hlen];
    f.read_exact(&mut hdr).ok()?;
    let mut data = Vec::new();
    f.read_to_end(&mut data).ok()?;
    let hdr: serde_json::Map<String, serde_json::Value> = serde_json::from_slice(&hdr).ok()?;
    let mut out = HashMap::new();
    for (k, v) in hdr {
        if k == "__metadata__" {
            continue;
        }
        if v.get("dtype")?.as_str()? != "F32" {
            return None;
        }
        let shape: Vec<usize> = v.get("shape")?.as_array()?.iter().map(|x| x.as_u64().map(|u| u as usize)).collect::<Option<_>>()?;
        let off = v.get("data_offsets")?.as_array()?;
        let (a, b) = (off.first()?.as_u64()? as usize, off.get(1)?.as_u64()? as usize);
        let vals = data.get(a..b)?.chunks_exact(4).map(|c| f32::from_le_bytes([c[0], c[1], c[2], c[3]])).collect();
        out.insert(k, (vals, shape));
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn windows_and_edges() {
        let text: Vec<char> = "a. b c".chars().collect();
        let offs = vec![(0, 2), (2, 4), (4, 6)];
        assert_eq!(text_windows(&text, &offs, 8), vec![(0, 3)]);
        assert!(sentence_end(&['x', '.', '"']));
        assert!(!sentence_end(&['x', '.', 'y']));
        assert_eq!(edge_distance(2, 3, 10, true, true), 10);
        assert_eq!(edge_distance(2, 3, 10, false, true), 2);
    }

    // The port against the Python model's fixture, when MOBILE_DETECTOR_DIR names an export folder
    // (scripts/detector/export_mobile.py) that holds detector-backbone.gguf. It reports the spans
    // found, the mask decisions (confidence 0.5 or more, internal/privacy/detect Threshold) that
    // agree, and how far the confidences move.
    #[test]
    fn matches_the_python_fixture() {
        let Ok(dir) = std::env::var("MOBILE_DETECTOR_DIR") else { return };
        let dir = PathBuf::from(dir);
        let fixture: Vec<serde_json::Value> = serde_json::from_slice(&std::fs::read(dir.join("detector-fixture.json")).unwrap()).unwrap();
        let mut e = Engine::load(&dir).expect("load");
        let (mut same, mut total, mut tok_ok) = (0, 0, 0);
        let (mut mask_same, mut mask_total) = (0, 0);
        let (mut dsum, mut dmax, mut dn) = (0f64, 0f64, 0);
        for f in &fixture {
            let text = f["text"].as_str().unwrap().to_string();
            let (ids, offs) = e.tokens(&text);
            let want_ids: Vec<i32> = f["ids"].as_array().unwrap().iter().map(|x| x.as_i64().unwrap() as i32).collect();
            let want_offs: Vec<(usize, usize)> =
                f["offsets"].as_array().unwrap().iter().map(|o| (o[0].as_u64().unwrap() as usize, o[1].as_u64().unwrap() as usize)).collect();
            if ids == want_ids && offs == want_offs {
                tok_ok += 1;
            }
            let got = e.extract(&[text.clone()]).unwrap().remove(0);
            let want: Vec<(usize, usize, String, f64)> = f["spans"]
                .as_array()
                .unwrap()
                .iter()
                .map(|s| {
                    (s["start"].as_u64().unwrap() as usize, s["end"].as_u64().unwrap() as usize, s["label"].as_str().unwrap().to_lowercase(), s["confidence"].as_f64().unwrap())
                })
                .collect();
            let got4: Vec<(usize, usize, String, f64)> = got.iter().map(|s| (s.start, s.end, s.label.clone(), s.confidence)).collect();
            let key = |v: &[(usize, usize, String, f64)], masked: bool| -> Vec<(usize, usize, String)> {
                v.iter().filter(|x| !masked || x.3 >= 0.5).map(|x| (x.0, x.1, x.2.clone())).collect()
            };
            let (wk, gk) = (key(&want, false), key(&got4, false));
            total += wk.len().max(gk.len());
            same += wk.iter().filter(|w| gk.contains(w)).count();
            let (wm, gm) = (key(&want, true), key(&got4, true));
            mask_total += wm.len().max(gm.len());
            mask_same += wm.iter().filter(|w| gm.contains(w)).count();
            for w in &want {
                if let Some(g) = got4.iter().find(|g| g.0 == w.0 && g.1 == w.1) {
                    let d = (g.3 - w.3).abs();
                    dsum += d;
                    dmax = dmax.max(d);
                    dn += 1;
                }
            }
            if gk != wk {
                eprintln!("DIFF {:?}\n want {:?}\n got  {:?}", text.chars().take(60).collect::<String>(), want, got4);
            }
        }
        eprintln!(
            "tokens {tok_ok}/{} texts, spans {same}/{total}, masked {mask_same}/{mask_total}, confidence diff mean {:.3} max {:.3}",
            fixture.len(),
            dsum / dn.max(1) as f64,
            dmax
        );
        assert_eq!(tok_ok, fixture.len(), "tokenization differs from Python");
    }
}
