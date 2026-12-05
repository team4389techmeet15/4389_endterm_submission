// Package relay hosts the fixed loopback read-only relay on 127.0.0.1:42872
// (DA-12, DA-17).
//
// Each session registers an ephemeral secret path bound to an egress handle and
// a correlation ID, defending against same-user local processes (A-01) and
// keeping RPC credentials and write or admin methods away from local services:
//
//   - /s/<32-hex>: JSON-RPC reads for a simulation fork (PurposeSim).
//   - /h/<32-hex>: JSON-RPC reads for the execution RPC of Helios (PurposeRPC).
//   - /b/<32-hex>/<path>: beacon API GET reads for the consensus server of
//     Helios (PurposeBeacon).
//   - /f/<32-hex>: JSON-RPC reads for the source of the local network's mainnet
//     copy (PurposeSim). Only this kind forwards an upstream chain ID of 1.
package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

const (
	// ListenAddr is the sole permitted TCP bind address for the loopback sim-relay.
	ListenAddr = "127.0.0.1:42872"
	// ExpectedHost is the exact Host header enforced on every relay HTTP request.
	ExpectedHost = "127.0.0.1:42872"
	// MaxRequestBytes caps incoming JSON-RPC request bodies at 1 MiB.
	MaxRequestBytes int64 = 1 << 20
	// MaxBatchSize caps JSON-RPC batch requests at 100 calls.
	MaxBatchSize = 100

	maxUpstreamResponseBytes = 4 << 20
	maxClientIDBytes         = 128

	writeTimeout = 60 * time.Second
)

// requestDeadline bounds the upstream work for one relay request. It stays
// under writeTimeout, so a long batch that keeps retrying under a lasting 429
// stops calling upstream before the server would drop its answer.
var requestDeadline = writeTimeout - 10*time.Second

// Explicit read-only JSON-RPC method allow-list for simulation forks.
// Write, signing, account, and admin methods are refused with JSON-RPC -32601
// without ever contacting upstream.
var allowedReadMethods = map[string]bool{
	"eth_chainId":               true,
	"eth_blockNumber":           true,
	"eth_getBlockByNumber":      true,
	"eth_getBlockByHash":        true,
	"eth_getBalance":            true,
	"eth_getCode":               true,
	"eth_getStorageAt":          true,
	"eth_getTransactionCount":   true,
	"eth_call":                  true,
	"eth_feeHistory":            true,
	"eth_gasPrice":              true,
	"eth_maxPriorityFeePerGas":  true,
	"eth_getLogs":               true,
	"eth_getTransactionByHash":  true,
	"eth_getTransactionReceipt": true,
	"eth_createAccessList":      true,
	"net_version":               true,
}

// AllowedRead reports whether method is permitted through the read-only sim-relay.
func AllowedRead(method string) bool {
	return allowedReadMethods[method]
}

// heliosExecAllowed reports whether a Helios execution session forwards method:
// the simulation reads plus eth_getProof and eth_getBlockReceipts, which
// Helios 0.12.1 uses to check receipts and logs (design section 6.3).
func heliosExecAllowed(method string) bool {
	return allowedReadMethods[method] || method == "eth_getProof" || method == "eth_getBlockReceipts"
}

type sessionKind byte

const (
	kindSim sessionKind = iota
	kindHeliosExec
	kindBeacon
	kindFork
)

// sessionPrefixes maps each URL prefix to the kind of session it serves.
var sessionPrefixes = map[string]sessionKind{"/s/": kindSim, "/h/": kindHeliosExec, "/b/": kindBeacon, "/f/": kindFork}

// beaconReader is the part of *egress.BeaconEndpoint that a beacon session uses.
type beaconReader interface {
	Get(ctx context.Context, relPath string) (*egress.Response, error)
}

type session struct {
	kind     sessionKind
	token    string
	endpoint *egress.RPCEndpoint // sim and Helios execution sessions
	beacon   beaconReader        // beacon sessions
	corrID   core.CorrelationID
	// scope is the unit of work of the context that opened the session. The relay's
	// reads arrive on the simulator's connection without that context, so the session
	// carries it to the journal rows.
	scope  string
	ctx    context.Context
	cancel context.CancelFunc
	// inflight bounds this session's concurrent upstream reads, so a fork
	// does not burst past a free RPC plan's rate limit.
	inflight chan struct{}
}

func (sess *session) allowed(method string) bool {
	if sess.kind == kindHeliosExec {
		return heliosExecAllowed(method)
	}
	return AllowedRead(method)
}

// MaxUpstreamPerSession is how many reads one session sends upstream at once.
// Anvil asks for many accounts and storage slots in parallel; free RPC plans
// answer HTTP 429 to such bursts.
const MaxUpstreamPerSession = 4

// upstreamRetryDelays are the waits before each retry of a read the upstream
// refused as rate limited (HTTP 429) or busy (HTTP 503). The reads are
// read-only and repeatable. len+1 attempts are made in all.
var upstreamRetryDelays = []time.Duration{300 * time.Millisecond, 900 * time.Millisecond, 2 * time.Second}

// Server manages the process-lifetime loopback read-only sim-relay on 127.0.0.1:42872.
type Server struct {
	expectedHost string
	listenAddr   string
	handler      http.Handler
	server       *http.Server
	listener     net.Listener
	lifetime     context.Context
	endLifetime  context.CancelFunc
	serveDone    chan struct{}

	nextID atomic.Uint64

	mu                sync.RWMutex
	available         bool
	unavailableReason string
	closed            bool
	sessions          map[string]*session
	// rateLimited records sessions (by correlation ID) whose upstream kept
	// answering 429 after the retries, with when it happened.
	rateLimited map[core.CorrelationID]time.Time
}

// Start binds 127.0.0.1:42872 and starts serving the loopback read-only sim-relay.
// If the port cannot be bound, Start returns a non-nil degraded Server with
// Available() == false so non-simulation features remain unaffected.
func Start() *Server {
	ln, err := net.Listen("tcp", ListenAddr)
	if err != nil {
		s := newServer()
		s.available = false
		if errors.Is(err, syscall.EADDRINUSE) {
			s.unavailableReason = "Another process is using the simulation relay port (127.0.0.1:42872)."
		} else {
			s.unavailableReason = "The simulation relay could not start on 127.0.0.1:42872."
		}
		return s
	}
	return serveOn(ln)
}

// serveOn serves the relay on an already bound listener. Production callers always use Start.
func serveOn(ln net.Listener) *Server {
	s := newServer()
	s.listener = ln
	s.available = true
	s.serveDone = make(chan struct{})
	s.server = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
		// Discard server logs so secret session paths are never written to stderr.
		ErrorLog: log.New(io.Discard, "", 0),
	}

	go func() {
		defer close(s.serveDone)
		_ = s.server.Serve(ln)
	}()

	return s
}

func newServer() *Server {
	lifetime, endLifetime := context.WithCancel(context.Background())
	s := &Server{
		expectedHost: ExpectedHost,
		listenAddr:   ListenAddr,
		lifetime:     lifetime,
		endLifetime:  endLifetime,
		sessions:     make(map[string]*session),
		rateLimited:  make(map[core.CorrelationID]time.Time),
	}
	s.handler = http.HandlerFunc(s.serveHTTP)
	return s
}

// Available reports whether the loopback sim-relay is bound and accepting sessions.
func (s *Server) Available() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.available && !s.closed
}

// UnavailableReason returns a safe human-readable explanation when Available() is false.
func (s *Server) UnavailableReason() string {
	if s == nil {
		return "simulation relay is not initialized"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.unavailableReason
}

// OpenSession mints a cryptographically random 32-hex session path /s/<token> bound
// to endpoint (which must be a PurposeSim *egress.RPCEndpoint), corrID and scope. Every
// upstream read of the session is journaled under scope, the core.ScopeFrom of the
// caller's context. An empty or unsafe scope files the reads under none.
// Calling closeFn revokes the path immediately (returning 404 thereafter) and cancels
// any in-flight upstream reads for that session.
// If the relay is unavailable, closed, or endpoint is invalid, returns ("", noop).
func (s *Server) OpenSession(endpoint *egress.RPCEndpoint, corrID, scope string) (sessionURL string, closeFn func()) {
	noop := func() {}
	if s == nil || endpoint == nil || endpoint.Purpose() != egress.PurposeSim {
		return "", noop
	}
	cid, ok := sessionCorrID(corrID)
	if !ok {
		return "", noop
	}
	token := s.addSession(&session{kind: kindSim, endpoint: endpoint, corrID: cid, scope: scope})
	if token == "" {
		return "", noop
	}
	var once sync.Once
	return "http://" + s.listenAddr + "/s/" + token, func() { once.Do(func() { s.removeSessions(token) }) }
}

// OpenForkSession mints a read-only session /f/<token> for the source of the local
// network's mainnet copy. endpoint must be a PurposeSim *egress.RPCEndpoint, so every
// read goes through egress with its journal and Tor routing. The session forwards only the
// reads of allowedReadMethods, and it alone forwards an upstream chain ID of 1. Every
// upstream read is journaled under scope, as in OpenSession. Calling closeFn revokes the
// path and cancels its in-flight reads. If the relay is unavailable, closed, or endpoint
// is invalid, it returns ("", noop).
func (s *Server) OpenForkSession(endpoint *egress.RPCEndpoint, corrID, scope string) (sessionURL string, closeFn func()) {
	noop := func() {}
	if s == nil || endpoint == nil || endpoint.Purpose() != egress.PurposeSim {
		return "", noop
	}
	cid, ok := sessionCorrID(corrID)
	if !ok {
		return "", noop
	}
	token := s.addSession(&session{kind: kindFork, endpoint: endpoint, corrID: cid, scope: scope})
	if token == "" {
		return "", noop
	}
	var once sync.Once
	return "http://" + s.listenAddr + "/f/" + token, func() { once.Do(func() { s.removeSessions(token) }) }
}

// OpenHeliosSessions mints the two read-only sessions that bundled Helios uses:
// execURL (/h/<token>) forwards JSON-RPC reads to exec, which must be a
// PurposeRPC *egress.RPCEndpoint, and beaconURL (/b/<token>) forwards beacon
// API GET reads to beacon. Calling closeFn revokes both paths and cancels their
// in-flight reads. If the relay is unavailable or an endpoint is invalid, it
// returns ("", "", noop).
func (s *Server) OpenHeliosSessions(exec *egress.RPCEndpoint, beacon *egress.BeaconEndpoint, corrID string) (execURL, beaconURL string, closeFn func()) {
	if beacon == nil {
		return "", "", func() {}
	}
	return s.openHeliosSessions(exec, beacon, corrID)
}

func (s *Server) openHeliosSessions(exec *egress.RPCEndpoint, beacon beaconReader, corrID string) (execURL, beaconURL string, closeFn func()) {
	noop := func() {}
	if s == nil || exec == nil || exec.Purpose() != egress.PurposeRPC {
		return "", "", noop
	}
	cid, ok := sessionCorrID(corrID)
	if !ok {
		return "", "", noop
	}
	execTok := s.addSession(&session{kind: kindHeliosExec, endpoint: exec, corrID: cid})
	if execTok == "" {
		return "", "", noop
	}
	beaconTok := s.addSession(&session{kind: kindBeacon, beacon: beacon, corrID: cid})
	if beaconTok == "" {
		s.removeSessions(execTok)
		return "", "", noop
	}
	var once sync.Once
	return "http://" + s.listenAddr + "/h/" + execTok,
		"http://" + s.listenAddr + "/b/" + beaconTok,
		func() { once.Do(func() { s.removeSessions(execTok, beaconTok) }) }
}

// sessionCorrID returns corrID if it is valid, or a fresh correlation ID.
func sessionCorrID(corrID string) (core.CorrelationID, bool) {
	cid := core.CorrelationID(corrID)
	if cid != "" && cid.Validate() == nil {
		return cid, true
	}
	cid, err := core.NewCorrelationID()
	return cid, err == nil
}

// addSession registers sess under a fresh random token and returns the token,
// or "" if the relay is unavailable or closed.
func (s *Server) addSession(sess *session) string {
	var rawTok [16]byte
	if _, err := rand.Read(rawTok[:]); err != nil {
		return ""
	}
	token := hex.EncodeToString(rawTok[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available || s.closed {
		return ""
	}
	sess.token = token
	sess.ctx, sess.cancel = context.WithCancel(s.lifetime)
	sess.inflight = make(chan struct{}, MaxUpstreamPerSession)
	s.sessions[token] = sess
	return token
}

// removeSessions revokes each token and cancels its in-flight reads.
func (s *Server) removeSessions(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, token := range tokens {
		if cur, ok := s.sessions[token]; ok {
			delete(s.sessions, token)
			cur.cancel()
		}
	}
}

// Close revokes all active sessions, shuts down the HTTP server, and waits for it to exit.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.available = false
	for tok, sess := range s.sessions {
		sess.cancel()
		delete(s.sessions, tok)
	}
	srv := s.server
	done := s.serveDone
	s.mu.Unlock()

	s.endLifetime()

	var err error
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = srv.Shutdown(ctx)
		if done != nil {
			<-done
		}
	}
	return err
}

func (s *Server) lookupSession(token string) *session {
	if !isHexToken32(token) {
		return nil
	}
	tokBytes := []byte(token)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.available || s.closed || len(s.sessions) == 0 {
		return nil
	}
	var matched *session
	for k, sess := range s.sessions {
		if subtle.ConstantTimeCompare([]byte(k), tokBytes) == 1 {
			matched = sess
		}
	}
	return matched
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	if r.Host != s.expectedHost {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}

	// The escaped path keeps any percent-encoding, so an encoded token or
	// beacon path never matches.
	path := r.URL.EscapedPath()
	if len(path) < 3 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	kind, ok := sessionPrefixes[path[:3]]
	if !ok || (kind != kindBeacon && r.URL.RawQuery != "") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	token, rest := path[3:], ""
	if kind == kindBeacon && len(token) > 32 {
		token, rest = token[:32], token[32:]
	}
	sess := s.lookupSession(token)
	if sess == nil || sess.kind != kind {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), requestDeadline)
	defer cancel()
	if kind == kindBeacon {
		s.serveBeacon(ctx, w, r, sess, rest)
		return
	}
	s.serveRPC(ctx, w, r, sess)
}

// serveRPC answers a JSON-RPC request or batch on a simulation or Helios execution session.
func (s *Server) serveRPC(ctx context.Context, w http.ResponseWriter, r *http.Request, sess *session) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid relay request", http.StatusBadRequest)
		return
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		http.Error(w, "invalid relay request", http.StatusBadRequest)
		return
	}

	var answers any
	switch trimmed[0] {
	case '[':
		items, ok := decodeBatchItems(trimmed)
		if !ok || len(items) == 0 || len(items) > MaxBatchSize {
			http.Error(w, "invalid relay batch", http.StatusBadRequest)
			return
		}
		results := make([]rpcResponse, len(items))
		for i, item := range items {
			results[i] = s.handleItem(ctx, sess, item)
		}
		answers = results
	case '{':
		answers = s.handleItem(ctx, sess, trimmed)
	default:
		http.Error(w, "invalid relay request", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answers)
}

// serveBeacon forwards one allow-listed beacon API GET read. It never echoes
// the upstream's body for a failed read.
func (s *Server) serveBeacon(ctx context.Context, w http.ResponseWriter, r *http.Request, sess *session, rest string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	relPath := rest
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		relPath += "?" + r.URL.RawQuery
	}
	if !egress.BeaconPathAllowed(relPath) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	fwdCtx, done := sess.forwardContext(ctx)
	defer done()
	resp, err := sess.upstream(fwdCtx, func(ctx context.Context) (*egress.Response, error) {
		return sess.beacon.Get(ctx, relPath)
	})
	switch {
	case err == nil && resp != nil && resp.StatusCode == http.StatusOK:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp.Body)
	case err == nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests:
		http.Error(w, "upstream rate limited", http.StatusTooManyRequests)
	default:
		http.Error(w, "upstream read failed", http.StatusBadGateway)
	}
}

type rpcRequest struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func decodeBatchItems(data []byte) ([]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var items []json.RawMessage
	if err := dec.Decode(&items); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return items, true
}

func (s *Server) handleItem(ctx context.Context, sess *session, data []byte) rpcResponse {
	ans := rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null")}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var req rpcRequest
	if err := dec.Decode(&req); err != nil || req.JSONRPC != "2.0" || len(req.ID) == 0 || req.Method == "" {
		ans.Error = &rpcError{Code: -32600, Message: "invalid request"}
		return ans
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		ans.Error = &rpcError{Code: -32600, Message: "invalid request"}
		return ans
	}
	if !isValidClientID(req.ID) {
		ans.Error = &rpcError{Code: -32600, Message: "invalid request"}
		return ans
	}
	ans.ID = req.ID

	if !sess.allowed(req.Method) {
		ans.Error = &rpcError{Code: -32601, Message: "method not found"}
		return ans
	}

	if sess.ctx.Err() != nil {
		ans.Error = &rpcError{Code: -32000, Message: "session closed"}
		return ans
	}

	params := req.Params
	if params == nil {
		params = []json.RawMessage{}
	}
	upstreamID := s.nextID.Add(1)
	payload, err := json.Marshal(struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      uint64            `json:"id"`
		Method  string            `json:"method"`
		Params  []json.RawMessage `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      upstreamID,
		Method:  req.Method,
		Params:  params,
	})
	if err != nil {
		ans.Error = &rpcError{Code: -32600, Message: "invalid request"}
		return ans
	}

	fwdCtx, done := sess.forwardContext(ctx)
	defer done()
	resp, err := sess.upstream(fwdCtx, func(ctx context.Context) (*egress.Response, error) {
		return sess.endpoint.PostJSON(ctx, payload)
	})
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		// Anvil and Helios retry -32005. Both use alloy's RetryBackoffLayer
		// (foundry crates/common/src/provider/mod.rs; helios 0.12.1
		// core/src/execution/providers/rpc.rs), whose policy retries code -32005
		// (alloy crates/json-rpc/src/response/error.rs, is_retry_err). Checked 2026-11-27.
		ans.Error = &rpcError{Code: -32005, Message: "upstream rate limited"}
		return ans
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || len(resp.Body) == 0 || len(resp.Body) > maxUpstreamResponseBytes {
		ans.Error = &rpcError{Code: -32000, Message: "upstream read failed"}
		return ans
	}

	result, ok := decodeUpstreamResult(resp.Body, upstreamID)
	if !ok {
		ans.Error = &rpcError{Code: -32000, Message: "upstream read failed"}
		return ans
	}
	if sess.kind != kindFork && (req.Method == "eth_chainId" || req.Method == "net_version") && isChainOne(result) {
		// Mainnet state may reach a local service only as the mainnet copy's source.
		s.removeSessions(sess.token)
		ans.Error = &rpcError{Code: -32603, Message: "chain 1 refused"}
		return ans
	}
	ans.Result = result
	return ans
}

// isChainOne reports an eth_chainId quantity or a net_version string that names chain 1.
func isChainOne(result json.RawMessage) bool {
	var text string
	if json.Unmarshal(result, &text) != nil {
		return false
	}
	if text == "1" {
		return true
	}
	digits, ok := strings.CutPrefix(strings.ToLower(text), "0x")
	return ok && strings.TrimLeft(digits, "0") == "1"
}

// forwardContext returns a context that ends with ctx or the session,
// whichever ends first, and carries the session's correlation ID and scope.
func (sess *session) forwardContext(ctx context.Context) (context.Context, func()) {
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	stopSess := context.AfterFunc(sess.ctx, cancelFwd)
	return core.WithScope(core.WithRef(fwdCtx, sess.corrID), sess.scope), func() {
		stopSess()
		cancelFwd()
	}
}

// upstream sends one read upstream, at most MaxUpstreamPerSession at a time
// per session, and retries it after a short wait while the upstream answers
// 429 or 503.
func (sess *session) upstream(ctx context.Context, send func(context.Context) (*egress.Response, error)) (*egress.Response, error) {
	select {
	case sess.inflight <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-sess.inflight }()
	for attempt := 0; ; attempt++ {
		resp, err := send(ctx)
		busy := err == nil && resp != nil &&
			(resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable)
		if !busy || attempt >= len(upstreamRetryDelays) {
			return resp, err
		}
		select {
		case <-time.After(upstreamRetryDelays[attempt]):
		case <-ctx.Done():
			return resp, err
		}
	}
}

func isValidClientID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxClientIDBytes {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var id any
	if err := dec.Decode(&id); err != nil {
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	switch id.(type) {
	case string, json.Number:
		return true
	default:
		return false
	}
}

func decodeUpstreamResult(data []byte, wantID uint64) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	opening, err := dec.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, 4)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		_, dup := fields[name]
		if err != nil || !ok || dup {
			return nil, false
		}
		if name != "jsonrpc" && name != "id" && name != "result" && name != "error" {
			return nil, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		fields[name] = raw
	}
	closing, err := dec.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}

	rawVer, hasVer := fields["jsonrpc"]
	rawID, hasID := fields["id"]
	if !hasVer || !hasID {
		return nil, false
	}
	var ver string
	var id uint64
	if json.Unmarshal(rawVer, &ver) != nil || ver != "2.0" ||
		json.Unmarshal(rawID, &id) != nil || id != wantID {
		return nil, false
	}

	result, hasResult := fields["result"]
	_, hasError := fields["error"]
	if !hasResult || hasError || !json.Valid(result) {
		return nil, false
	}
	return append(json.RawMessage(nil), result...), true
}

func isHexToken32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
