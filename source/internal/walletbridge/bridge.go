// Package walletbridge hosts the fixed loopback browser bridge for EIP-6963
// wallet connection, network switching, and strictly typed signing, DeFi call,
// atomic batch, atomic DeFi call batch, ERC-7715 grant, and grant revoke
// operations (DA-14).
//
// This package is structurally isolated: it imports only internal/core,
// internal/chain (for the payload type), internal/chain/decode, and the Go
// standard library, never touches secrets/SQLite/model/RPC packages, and binds
// exclusively to 127.0.0.1:42871.
package walletbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"accesslayer/internal/core"
)

const (
	// ListenAddr is the sole permitted TCP bind address for the loopback wallet bridge (DA-14).
	ListenAddr = "127.0.0.1:42871"
	// ExpectedHost is the exact Host header enforced on every bridge HTTP request.
	ExpectedHost = "127.0.0.1:42871"
	// ExpectedOrigin is the exact Origin header enforced on every state-changing POST.
	ExpectedOrigin = "http://127.0.0.1:42871"
	// OpenRouterOAuthPathPrefix is the callback path. The OAuth state follows it as the
	// last path segment, so the provider can append ?code=... freely.
	OpenRouterOAuthPathPrefix = "/oauth/openrouter/"
	// ChatGPTCallbackPath is the Sign in with ChatGPT redirect path. OpenAI requires the
	// scheme, host and path to stay identical across sign-ins.
	ChatGPTCallbackPath = "/auth/callback"
	// DefaultOperationTTL bounds how long a single connect/switch operation remains valid.
	DefaultOperationTTL = 5 * time.Minute
	// MaxOperationTTL caps custom test or caller TTL values.
	MaxOperationTTL = 15 * time.Minute

	// BridgeCSP is the strict Content-Security-Policy returned on every bridge response.
	// 'wasm-unsafe-eval' lets the Railgun prover compile WebAssembly (DA-52); string
	// evaluation stays blocked.
	BridgeCSP = "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'"

	maxSessionBodyBytes = 4096
	maxResultBodyBytes  = 8192
	maxProviderNameLen  = 80
	maxErrorCodeLen     = 64
	resultCallbackTTL   = 5 * time.Second

	matchingAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

//go:embed embedded/index.html embedded/app.js embedded/app.css
var embeddedAssets embed.FS

var (
	// ErrBridgeUnavailable indicates the fixed loopback port could not be bound or the bridge is closed.
	ErrBridgeUnavailable = errors.New("loopback wallet bridge is unavailable")
	// ErrInvalidBrowser indicates no browser bundle identifier was supplied when launching the bridge.
	ErrInvalidBrowser = errors.New("browser bundle identifier is required")
	// ErrInvalidLocalRPC indicates a local test network address that is not exactly
	// http://127.0.0.1:<1024..65535>, or one given for a chain other than 31337.
	ErrInvalidLocalRPC = errors.New("local test network address must be http://127.0.0.1 with a port from 1024, for chain 31337 only")
)

// OperationKind identifies a strictly typed wallet bridge operation.
type OperationKind string

const (
	KindConnect      OperationKind = "connect"
	KindSwitch       OperationKind = "switch"
	KindSignTx       OperationKind = "sign_tx"
	KindSignCall     OperationKind = "sign_call"
	KindSendBatch    OperationKind = "send_batch"
	KindSendCalls    OperationKind = "send_calls"
	KindRequestGrant OperationKind = "request_grant"
	KindDisableGrant OperationKind = "disable_grant"
)

// ResultStatus enumerates the allowed terminal outcomes reported by the bridge page.
type ResultStatus string

const (
	StatusOK                ResultStatus = "ok"
	StatusRejected          ResultStatus = "rejected"
	StatusUnrecognizedChain ResultStatus = "unrecognized_chain"
	StatusNoProvider        ResultStatus = "no_provider"
	StatusAtomicUnsupported ResultStatus = "atomic_unsupported"
	StatusError             ResultStatus = "error"
)

// Operation is the safe, secret-free metadata for an active wallet bridge operation.
type Operation struct {
	OperationID   string        `json:"operationId"`
	Kind          OperationKind `json:"kind"`
	MatchingCode  string        `json:"matchingCode"`
	TargetChainID core.ChainID  `json:"targetChainId,omitempty"`
	ExpiresAt     time.Time     `json:"expiresAt"`
}

// Result is the validated, single-use terminal payload delivered to Config.OnResult.
type Result struct {
	OperationID   string              `json:"operationId"`
	Kind          OperationKind       `json:"kind"`
	Status        ResultStatus        `json:"status"`
	Address       core.Address        `json:"-"`
	HasAddress    bool                `json:"hasAddress,omitempty"`
	ChainID       core.ChainID        `json:"chainId,omitempty"`
	HasChainID    bool                `json:"hasChainId,omitempty"`
	TargetChainID core.ChainID        `json:"targetChainId,omitempty"`
	ProviderName  string              `json:"providerName,omitempty"`
	ErrorCode     string              `json:"errorCode,omitempty"`
	ErrorMessage  string              `json:"errorMessage,omitempty"`
	SignTx        *SignTxResult       `json:"signTx,omitempty"`
	SignCall      *SignTxResult       `json:"signCall,omitempty"`
	SendBatch     *SendBatchResult    `json:"sendBatch,omitempty"`
	SendCalls     *SendBatchResult    `json:"sendCalls,omitempty"`
	RequestGrant  *RequestGrantResult `json:"requestGrant,omitempty"`
	DisableGrant  *SignTxResult       `json:"disableGrant,omitempty"`
	Railgun       *RailgunResult      `json:"railgun,omitempty"`
}

// Config configures a Bridge instance.
type Config struct {
	// OpenURL launches the fixed loopback bridge URL in the selected installed browser.
	OpenURL func(ctx context.Context, browserBundleID string, bridgeURL string) error
	// OnResult receives each accepted, validated, single-use wallet bridge result.
	// It runs while the bridge holds its commit lock, so it must return promptly, honor ctx,
	// and never call Cancel, Start*, or Close (those would deadlock).
	OnResult func(ctx context.Context, res Result) error
	// OnOAuthCallback receives validated OpenRouter OAuth PKCE callbacks on /oauth/openrouter.
	OnOAuthCallback func(ctx context.Context, state, code string) error
	// OnChatGPTCallback receives Sign in with ChatGPT callbacks on /auth/callback.
	OnChatGPTCallback func(ctx context.Context, cb ChatGPTCallback) error
	// TTL overrides DefaultOperationTTL (clamped to <= MaxOperationTTL).
	TTL time.Duration
	// Clock overrides time.Now for deterministic expiry tests.
	Clock func() time.Time
	// WalletRPC forwards one JSON-RPC body that a browser wallet sent to
	// /rpc/<chainId>/<token> (DA-79). It checks the token and the chain. Nil serves no
	// wallet RPC.
	WalletRPC func(ctx context.Context, chainID uint64, token string, body []byte) ([]byte, error)
	// OnEngineLog receives Railgun engine log and error lines, already cleaned. Nil drops them.
	OnEngineLog func(line string)
}

// opPayload holds the typed request of one operation. At most one field is set, and
// connect and switch set none.
type opPayload struct {
	signTx       *sessionSignTx
	signCall     *sessionSignCall
	sendBatch    *sessionSendBatch
	sendCalls    *sessionSendCalls
	requestGrant *sessionRequestGrant
	disableGrant *sessionDisableGrant
}

type activeOp struct {
	op           Operation
	expectedFrom core.Address
	// localRPC is the local test network's address for the 4902 guidance, or "".
	localRPC       string
	payload        opPayload
	railgun        *railgunState
	bootstrapToken string
	bootstrapUsed  bool
	sessionToken   string
	sessionIssued  bool
	resultConsumed bool
}

// Bridge manages the process-lifetime loopback wallet bridge server on 127.0.0.1:42871.
type Bridge struct {
	cfg       Config
	clock     func() time.Time
	ttl       time.Duration
	indexHTML []byte
	appJS     []byte
	appCSS    []byte
	handler   http.Handler
	server    *http.Server
	listener  net.Listener
	// commitMu serializes result delivery with Cancel, Start and Close so that once Cancel
	// returns, no result accepted before it can still be writing wallet state.
	// Lock order: commitMu before mu.
	commitMu          sync.Mutex
	mu                sync.Mutex
	lifetime          context.Context
	endLifetime       context.CancelFunc
	available         bool
	unavailableReason string
	closed            bool
	active            *activeOp
	// engine is the background Railgun engine (DA-54), independent of active.
	engine *engineState
	// enginePickup overrides the engine command pickup timeout (tests).
	enginePickup time.Duration
	serveDone    chan struct{}
}

// Start binds 127.0.0.1:42871 and starts serving the loopback wallet bridge.
// If the port cannot be bound, Start returns a non-nil degraded Bridge with
// Available() == false so chat and watch-only remain fully usable (DA-14).
func Start(cfg Config) *Bridge {
	ln, err := net.Listen("tcp", ListenAddr)
	if err != nil {
		b := newBridge(cfg)
		b.available = false
		if errors.Is(err, syscall.EADDRINUSE) {
			b.unavailableReason = "Another app is using the wallet connection port (127.0.0.1:42871), usually a second copy of Access Layer. Quit the other copy, then reopen this one to connect a wallet. Chat and watching an address still work."
		} else {
			b.unavailableReason = "The wallet connection could not start on 127.0.0.1:42871. Chat and watching an address still work."
		}
		return b
	}
	return serveOn(cfg, ln)
}

// serveOn serves the bridge on an already bound listener. Tests use it with an
// ephemeral port; the Host check still requires ExpectedHost.
func serveOn(cfg Config, ln net.Listener) *Bridge {
	b := newBridge(cfg)
	b.listener = ln
	b.available = true
	b.serveDone = make(chan struct{})
	b.server = &http.Server{
		Handler:           b.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	go func() {
		defer close(b.serveDone)
		_ = b.server.Serve(ln)
	}()

	return b
}

func newBridge(cfg Config) *Bridge {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultOperationTTL
	} else if ttl > MaxOperationTTL {
		ttl = MaxOperationTTL
	}

	indexHTML, err := embeddedAssets.ReadFile("embedded/index.html")
	if err != nil {
		panic("walletbridge: missing embedded/index.html: " + err.Error())
	}
	appJS, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		panic("walletbridge: missing embedded/app.js: " + err.Error())
	}
	appCSS, err := embeddedAssets.ReadFile("embedded/app.css")
	if err != nil {
		panic("walletbridge: missing embedded/app.css: " + err.Error())
	}

	lifetime, endLifetime := context.WithCancel(context.Background())
	b := &Bridge{
		cfg:         cfg,
		clock:       clock,
		ttl:         ttl,
		indexHTML:   indexHTML,
		appJS:       appJS,
		appCSS:      appCSS,
		lifetime:    lifetime,
		endLifetime: endLifetime,
	}
	b.handler = http.HandlerFunc(b.serveHTTP)
	return b
}

// Available reports whether the loopback bridge listener is active.
func (b *Bridge) Available() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.available && !b.closed
}

// UnavailableReason returns a user-safe explanation when Available() is false.
func (b *Bridge) UnavailableReason() string {
	if b == nil {
		return "Loopback wallet bridge is not initialized."
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "Loopback wallet bridge has been closed."
	}
	return b.unavailableReason
}

// Handler exposes the bridge's HTTP handler for in-process verification tests.
func (b *Bridge) Handler() http.Handler {
	if b == nil {
		return http.NotFoundHandler()
	}
	return b.handler
}

// ActiveOperation returns safe metadata for the current unexpired operation, or nil if none.
func (b *Bridge) ActiveOperation() *Operation {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == nil {
		return nil
	}
	if b.clock().After(b.active.op.ExpiresAt) {
		b.clearActiveLocked()
		return nil
	}
	cp := b.active.op
	return &cp
}

// StartConnect starts a new EIP-6963 connect operation, invalidating any prior active operation.
func (b *Bridge) StartConnect(ctx context.Context, browserBundleID string) (Operation, error) {
	return b.startOperation(ctx, browserBundleID, KindConnect, 0, "", core.Address{}, opPayload{}, nil)
}

// StartSwitch starts a separate network-switch operation to a chain of the chain table
// (each listed mainnet refused).
// localRPC is "" or, for chain 31337 only, the local test network's address exactly as
// http://127.0.0.1:<1024..65535>. The page shows it when the wallet answers 4902, so the
// user can add the network by hand; the bridge never calls wallet_addEthereumChain (DA-14).
func (b *Bridge) StartSwitch(ctx context.Context, browserBundleID string, targetChain core.ChainID, localRPC string) (Operation, error) {
	if err := targetChain.Validate(); err != nil {
		return Operation{}, err
	}
	if localRPC != "" && (targetChain != core.Anvil || !validLocalRPC(localRPC)) {
		return Operation{}, ErrInvalidLocalRPC
	}
	return b.startOperation(ctx, browserBundleID, KindSwitch, targetChain, localRPC, core.Address{}, opPayload{}, nil)
}

// validLocalRPC reports whether raw is exactly http://127.0.0.1:<port> with a
// canonical decimal port from 1024 to 65535.
func validLocalRPC(raw string) bool {
	rest, ok := strings.CutPrefix(raw, "http://127.0.0.1:")
	if !ok {
		return false
	}
	port, err := strconv.Atoi(rest)
	return err == nil && strconv.Itoa(port) == rest && port >= 1024 && port <= 65535
}

// StartSignTx validates a typed single-payment request (EIP-55 addresses,
// chain of the chain table, canonical payload via chain/decode) and opens the bridge.
func (b *Bridge) StartSignTx(ctx context.Context, browserBundleID string, req SignTxRequest) (Operation, error) {
	fromAddr, payload, err := validateSignTxRequest(req)
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindSignTx, req.ChainID, "", fromAddr, opPayload{signTx: payload}, req.BeforeOpen)
}

// StartSendBatch validates a typed 2-to-10-call atomic batch request (each call
// canonically decoded via chain/decode) and opens the bridge for EIP-5792 wallet_sendCalls.
func (b *Bridge) StartSendBatch(ctx context.Context, browserBundleID string, req SendBatchRequest) (Operation, error) {
	fromAddr, payload, err := validateSendBatchRequest(req)
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindSendBatch, req.ChainID, "", fromAddr, opPayload{sendBatch: payload}, req.BeforeOpen)
}

// StartRequestGrant validates a typed ERC-7715 execution permission request and
// opens the bridge for wallet_requestExecutionPermissions.
func (b *Bridge) StartRequestGrant(ctx context.Context, browserBundleID string, req RequestGrantRequest) (Operation, error) {
	fromAddr, payload, err := validateRequestGrantRequest(req)
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindRequestGrant, req.ChainID, "", fromAddr, opPayload{requestGrant: payload}, req.BeforeOpen)
}

func (b *Bridge) startOperation(
	ctx context.Context,
	browserBundleID string,
	kind OperationKind,
	targetChain core.ChainID,
	localRPC string,
	expectedFrom core.Address,
	payload opPayload,
	beforeOpen func(context.Context, Operation) error,
) (Operation, error) {
	return b.startOperationWith(ctx, browserBundleID, kind, targetChain, expectedFrom, beforeOpen, func(e *activeOp) {
		e.localRPC, e.payload = localRPC, payload
	})
}

func (b *Bridge) startOperationWith(
	ctx context.Context,
	browserBundleID string,
	kind OperationKind,
	targetChain core.ChainID,
	expectedFrom core.Address,
	beforeOpen func(context.Context, Operation) error,
	configure func(*activeOp),
) (Operation, error) {
	if b == nil {
		return Operation{}, ErrBridgeUnavailable
	}
	bundleID := strings.TrimSpace(browserBundleID)
	if bundleID == "" {
		return Operation{}, ErrInvalidBrowser
	}

	opID, err := randomHex(16)
	if err != nil {
		return Operation{}, fmt.Errorf("walletbridge: operation id entropy failed: %w", err)
	}
	bootstrapToken, err := randomHex(32)
	if err != nil {
		return Operation{}, fmt.Errorf("walletbridge: bootstrap token entropy failed: %w", err)
	}
	matchingCode, err := randomMatchingCode()
	if err != nil {
		return Operation{}, fmt.Errorf("walletbridge: matching code entropy failed: %w", err)
	}

	b.commitMu.Lock()
	b.mu.Lock()
	if !b.available || b.closed {
		b.mu.Unlock()
		b.commitMu.Unlock()
		return Operation{}, ErrBridgeUnavailable
	}
	entry := &activeOp{
		op: Operation{
			OperationID:   opID,
			Kind:          kind,
			MatchingCode:  matchingCode,
			TargetChainID: targetChain,
			ExpiresAt:     b.clock().Add(b.ttl),
		},
		expectedFrom:   expectedFrom,
		bootstrapToken: bootstrapToken,
	}
	configure(entry)
	if beforeOpen != nil {
		// Keep the operation private until its durable execution binding exists.
		// Holding commitMu prevents another Start or Cancel from interleaving.
		b.mu.Unlock()
		if err := beforeOpen(ctx, entry.op); err != nil {
			b.commitMu.Unlock()
			return Operation{}, err
		}
		b.mu.Lock()
	}
	// Supersede and invalidate any prior operation's bootstrap/session tokens immediately.
	b.clearActiveLocked()
	b.active = entry
	opCopy := entry.op
	b.mu.Unlock()
	b.commitMu.Unlock()

	bridgeURL := ExpectedOrigin + "/#" + bootstrapToken
	if b.cfg.OpenURL != nil {
		if err := b.cfg.OpenURL(ctx, bundleID, bridgeURL); err != nil {
			b.mu.Lock()
			if b.active == entry {
				b.clearActiveLocked()
			}
			b.mu.Unlock()
			return Operation{}, err
		}
	}
	return opCopy, nil
}

// Cancel invalidates any active operation and its tokens so stale tabs cannot mutate state.
// It returns only after any result accepted earlier has finished its OnResult callback.
func (b *Bridge) Cancel(_ context.Context) error {
	if b == nil {
		return nil
	}
	b.commitMu.Lock()
	defer b.commitMu.Unlock()
	b.mu.Lock()
	b.clearActiveLocked()
	b.mu.Unlock()
	return nil
}

// Close shuts down the loopback listener and invalidates any active operation.
func (b *Bridge) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	// End the lifetime first so an in-flight OnResult stops, then wait for it.
	b.endLifetime()
	b.commitMu.Lock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.commitMu.Unlock()
		return nil
	}
	b.closed = true
	b.available = false
	b.clearActiveLocked()
	b.stopEngineLocked(b.engine)
	b.engine = nil
	srv := b.server
	done := b.serveDone
	b.mu.Unlock()
	b.commitMu.Unlock()

	if srv == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
	}
	err := srv.Shutdown(ctx)
	if done != nil {
		<-done
	}
	return err
}

func (b *Bridge) clearActiveLocked() {
	if b.active != nil {
		b.active.bootstrapToken = ""
		b.active.sessionToken = ""
		b.active.payload = opPayload{}
		if b.active.railgun != nil {
			b.active.railgun.wipe()
			// The proxy's endpoints close off the lock; their in-flight requests finish.
			if c, ok := b.active.railgun.req.Proxy.(io.Closer); ok {
				go c.Close()
			}
			b.active.railgun = nil
		}
		b.active.bootstrapUsed = true
		b.active.resultConsumed = true
		b.active = nil
	}
}

func (b *Bridge) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Set strict security headers on EVERY response including error responses (DA-14).
	h := w.Header()
	h.Set("Content-Security-Policy", BridgeCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")

	// Reject any Host header other than exact 127.0.0.1:42871 (prevents DNS rebinding).
	if r.Host != ExpectedHost {
		writeJSONError(w, http.StatusForbidden, "forbidden_host")
		return
	}

	switch r.URL.Path {
	case "/":
		b.serveStatic(w, r, "text/html; charset=utf-8", b.indexHTML)
	case "/app.js":
		b.serveStatic(w, r, "application/javascript; charset=utf-8", b.appJS)
	case "/app.css":
		b.serveStatic(w, r, "text/css; charset=utf-8", b.appCSS)
	case "/session":
		b.handleSession(w, r)
	case "/result":
		b.handleResult(w, r)
	case "/railgun.js":
		b.serveRailgunJS(w, r)
	case "/engine", "/engine.js", "/engine/session", "/engine/next", "/engine/reply", "/engine/status":
		b.serveEngine(w, r)
	case ChatGPTCallbackPath:
		b.handleChatGPTCallback(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/railgun/p/") {
			b.handleRailgunProxy(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, OpenRouterOAuthPathPrefix) {
			b.handleOpenRouterOAuth(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, WalletRPCPathPrefix) {
			b.handleWalletRPC(w, r)
			return
		}
		writeJSONError(w, http.StatusNotFound, "not_found")
	}
}

func (b *Bridge) handleOpenRouterOAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthPage(w, http.StatusMethodNotAllowed, "Sign-in failed", "This sign-in link is not valid. Return to Access Layer and try again.")
		return
	}
	if b.cfg.OnOAuthCallback == nil {
		writeOAuthPage(w, http.StatusNotFound, "Sign-in unavailable", "Access Layer is not ready to receive the sign-in. Return to Access Layer and try again.")
		return
	}
	state := strings.TrimPrefix(r.URL.Path, OpenRouterOAuthPathPrefix)
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if !validOAuthState(state) || code == "" || len(code) > 512 {
		writeOAuthPage(w, http.StatusBadRequest, "Sign-in failed", "The sign-in response was incomplete. Return to Access Layer and try again.")
		return
	}
	if err := b.cfg.OnOAuthCallback(r.Context(), state, code); err != nil {
		writeOAuthPage(w, http.StatusBadRequest, "Sign-in failed", "OpenRouter sign-in could not be completed, or it expired. Return to Access Layer and try again, or enter an API key.")
		return
	}
	writeOAuthPage(w, http.StatusOK, "Signed in", "Signed in with OpenRouter. You can close this tab and return to Access Layer.")
}

// ChatGPTCallback carries the query parameters of a Sign in with ChatGPT redirect.
type ChatGPTCallback struct {
	State    string
	Code     string
	ClientID string
	Scope    string
	Error    string
}

func (b *Bridge) handleChatGPTCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthPage(w, http.StatusMethodNotAllowed, "Sign-in failed", "This sign-in link is not valid. Return to Access Layer and try again.")
		return
	}
	if b.cfg.OnChatGPTCallback == nil {
		writeOAuthPage(w, http.StatusNotFound, "Sign-in unavailable", "Access Layer is not ready to receive the sign-in. Return to Access Layer and try again.")
		return
	}
	q := r.URL.Query()
	for _, k := range []string{"state", "code", "client_id", "error"} {
		if len(q[k]) > 1 {
			writeOAuthPage(w, http.StatusBadRequest, "Sign-in failed", "The sign-in response was malformed. Return to Access Layer and try again.")
			return
		}
	}
	cb := ChatGPTCallback{
		State:    q.Get("state"),
		Code:     q.Get("code"),
		ClientID: q.Get("client_id"),
		Scope:    q.Get("scope"),
		Error:    q.Get("error"),
	}
	if !validOAuthState(cb.State) || len(cb.Code) > 2048 || len(cb.ClientID) > 256 || len(cb.Scope) > 512 || len(cb.Error) > 128 ||
		(cb.Code == "" && cb.Error == "") {
		writeOAuthPage(w, http.StatusBadRequest, "Sign-in failed", "The sign-in response was incomplete. Return to Access Layer and try again.")
		return
	}
	if err := b.cfg.OnChatGPTCallback(r.Context(), cb); err != nil {
		writeOAuthPage(w, http.StatusBadRequest, "Sign-in failed", "ChatGPT sign-in could not be completed, or it expired. Return to Access Layer for details.")
		return
	}
	writeOAuthPage(w, http.StatusOK, "Signed in", "Signed in with ChatGPT. You can close this tab and return to Access Layer.")
}

// validOAuthState accepts 1 to 128 characters from [A-Za-z0-9_-].
func validOAuthState(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// writeOAuthPage writes a static HTML page. title and msg are constants from this file,
// never request data, so no escaping is needed. The page runs no script and uses no styles.
func writeOAuthPage(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "<!doctype html><meta charset=\"utf-8\"><title>"+title+"</title><h1>"+title+"</h1><p>"+msg+"</p>")
}

func (b *Bridge) serveStatic(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if orig := r.Header.Get("Origin"); orig != "" && orig != ExpectedOrigin {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type sessionRequest struct {
	Token string `json:"token"`
}

type sessionResponse struct {
	OperationID     string               `json:"operationId"`
	Kind            OperationKind        `json:"kind"`
	TargetChainID   uint64               `json:"targetChainId,omitempty"`
	TargetChainHex  string               `json:"targetChainHex,omitempty"`
	TargetChainName string               `json:"targetChainName,omitempty"`
	LocalRPCURL     string               `json:"localRpcUrl,omitempty"`
	MatchingCode    string               `json:"matchingCode"`
	SessionToken    string               `json:"sessionToken"`
	SignTx          *sessionSignTx       `json:"signTx,omitempty"`
	SignCall        *sessionSignCall     `json:"signCall,omitempty"`
	SendBatch       *sessionSendBatch    `json:"sendBatch,omitempty"`
	SendCalls       *sessionSendCalls    `json:"sendCalls,omitempty"`
	RequestGrant    *sessionRequestGrant `json:"requestGrant,omitempty"`
	DisableGrant    *sessionDisableGrant `json:"disableGrant,omitempty"`
	Railgun         *sessionRailgun      `json:"railgun,omitempty"`
}

func (b *Bridge) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if r.Header.Get("Origin") != ExpectedOrigin {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return
	}

	var req sessionRequest
	if status, code := decodeStrictJSON(w, r.Body, maxSessionBodyBytes, &req, sessionRequestKeys); status != 0 {
		writeJSONError(w, status, code)
		return
	}
	if !isHexToken64(req.Token) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_token")
		return
	}

	newSessionToken, err := randomHex(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "entropy_error")
		return
	}

	// Every failure answers invalid_token so a caller without the token learns nothing
	// about whether an operation exists, expired, or already started.
	b.mu.Lock()
	if b.active != nil && b.clock().After(b.active.op.ExpiresAt) {
		b.clearActiveLocked()
	}
	if b.active == nil || b.active.bootstrapUsed || len(b.active.bootstrapToken) != 64 ||
		subtle.ConstantTimeCompare([]byte(req.Token), []byte(b.active.bootstrapToken)) != 1 {
		b.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid_token")
		return
	}

	// Atomically consume the one-time bootstrap token and issue the in-memory session token.
	b.active.bootstrapUsed = true
	b.active.bootstrapToken = ""
	b.active.sessionToken = newSessionToken
	b.active.sessionIssued = true

	resp := sessionResponse{
		OperationID:  b.active.op.OperationID,
		Kind:         b.active.op.Kind,
		MatchingCode: b.active.op.MatchingCode,
		SessionToken: newSessionToken,
		SignTx:       b.active.payload.signTx,
		SignCall:     b.active.payload.signCall,
		SendBatch:    b.active.payload.sendBatch,
		SendCalls:    b.active.payload.sendCalls,
		RequestGrant: b.active.payload.requestGrant,
		DisableGrant: b.active.payload.disableGrant,
	}
	if b.active.railgun != nil {
		resp.Railgun = b.active.railgun.session(b.active.op.ExpiresAt)
	}
	if b.active.op.TargetChainID != 0 {
		resp.TargetChainID = uint64(b.active.op.TargetChainID)
		resp.TargetChainHex = b.active.op.TargetChainID.Hex()
		resp.TargetChainName = b.active.op.TargetChainID.Name()
	}
	resp.LocalRPCURL = b.active.localRPC
	b.mu.Unlock()

	writeJSON(w, http.StatusOK, resp)
}

type resultRequest struct {
	OperationID  string          `json:"operationId"`
	Status       string          `json:"status"`
	Address      string          `json:"address,omitempty"`
	ChainIDHex   string          `json:"chainIdHex,omitempty"`
	ProviderName string          `json:"providerName,omitempty"`
	ErrorCode    string          `json:"errorCode,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
	TxHash       string          `json:"txHash,omitempty"`
	BatchCallID  string          `json:"batchCallId,omitempty"`
	RawGrantJSON json.RawMessage `json:"rawGrantJson,omitempty"`
	// Railgun result fields (DA-52).
	ZkAddress         string                 `json:"zkAddress,omitempty"`
	SpendingPublicKey string                 `json:"spendingPublicKey,omitempty"`
	Balances          []railgunResultBalance `json:"balances,omitempty"`
	ScanComplete      bool                   `json:"scanComplete,omitempty"`
	ScanPercent       *int                   `json:"scanPercent,omitempty"`
}

func (b *Bridge) handleResult(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if r.Header.Get("Origin") != ExpectedOrigin {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return
	}

	presentedSession := r.Header.Get("X-Bridge-Session")
	if !isHexToken64(presentedSession) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_session")
		return
	}

	// Verify active session before parsing untrusted payload.
	b.mu.Lock()
	// One code for every auth failure, so a local caller without the session token cannot
	// tell whether an operation exists, expired, or was claimed by a page.
	entry, _ := b.verifyActiveSessionLocked(presentedSession)
	if entry == nil {
		b.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid_session")
		return
	}
	expectedOp := entry.op
	expectedFrom := entry.expectedFrom
	b.mu.Unlock()

	maxBytes := int64(maxResultBodyBytes)
	if expectedOp.Kind == KindRequestGrant {
		maxBytes = int64(maxGrantResultBodyBytes)
	}
	if n := railgunResultBody(expectedOp.Kind); n > 0 {
		maxBytes = n
	}

	var req resultRequest
	if status, code := decodeStrictJSON(w, r.Body, maxBytes, &req, resultKeysForKind(expectedOp.Kind)); status != 0 {
		writeJSONError(w, status, code)
		return
	}

	if subtle.ConstantTimeCompare([]byte(req.OperationID), []byte(expectedOp.OperationID)) != 1 {
		writeJSONError(w, http.StatusBadRequest, "operation_id_mismatch")
		return
	}

	var res Result
	var errCode string
	if expectedOp.Kind == KindRailgun {
		b.mu.Lock()
		res, errCode = validateRailgunResultRequest(expectedOp, expectedFrom, entry.railgun, req)
		b.mu.Unlock()
	} else {
		res, errCode = validateResultRequest(expectedOp, expectedFrom, req)
	}
	if errCode != "" {
		writeJSONError(w, http.StatusBadRequest, errCode)
		return
	}

	// Atomically verify the exact same session is still active/unexpired and consume it.
	// commitMu stays held through OnResult so Cancel cannot return mid-delivery.
	b.commitMu.Lock()
	defer b.commitMu.Unlock()
	b.mu.Lock()
	current, _ := b.verifyActiveSessionLocked(presentedSession)
	if current == nil || current != entry {
		b.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid_session")
		return
	}
	b.clearActiveLocked()
	onResult := b.cfg.OnResult
	b.mu.Unlock()

	if onResult != nil {
		cbCtx, cancel := context.WithTimeout(b.lifetime, resultCallbackTTL)
		err := onResult(cbCtx, res)
		cancel()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "result_persist_failed")
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (b *Bridge) verifyActiveSessionLocked(presentedSession string) (*activeOp, string) {
	if b.active == nil {
		return nil, "no_active_operation"
	}
	if b.clock().After(b.active.op.ExpiresAt) {
		b.clearActiveLocked()
		return nil, "operation_expired"
	}
	if !b.active.sessionIssued || b.active.resultConsumed || len(b.active.sessionToken) != 64 {
		return nil, "session_not_ready"
	}
	if subtle.ConstantTimeCompare([]byte(presentedSession), []byte(b.active.sessionToken)) != 1 {
		return nil, "invalid_session"
	}
	return b.active, ""
}

func validateResultRequest(op Operation, expectedFrom core.Address, req resultRequest) (Result, string) {
	status := ResultStatus(req.Status)
	switch status {
	case StatusOK, StatusRejected, StatusNoProvider, StatusError:
	case StatusUnrecognizedChain:
		// EIP-3326 4902 can only answer wallet_switchEthereumChain.
		if op.Kind != KindSwitch {
			return Result{}, "invalid_status"
		}
	case StatusAtomicUnsupported:
		// EIP-5792 atomic capability refusal can only answer an atomic batch.
		if op.Kind != KindSendBatch && op.Kind != KindSendCalls {
			return Result{}, "invalid_status"
		}
	default:
		return Result{}, "invalid_status"
	}

	res := Result{
		OperationID:   op.OperationID,
		Kind:          op.Kind,
		Status:        status,
		TargetChainID: op.TargetChainID,
		ProviderName:  sanitizeProviderName(req.ProviderName),
		ErrorCode:     sanitizeErrorCode(req.ErrorCode),
		ErrorMessage:  sanitizeWalletMessage(req.ErrorMessage),
	}

	if status != StatusOK {
		// Non-ok results must not smuggle wallet, transaction, batch, or grant payloads.
		if req.Address != "" || req.ChainIDHex != "" || req.TxHash != "" || req.BatchCallID != "" || len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		return res, ""
	}

	addr, err := core.ParseAddress(req.Address)
	if err != nil {
		return Result{}, "invalid_address"
	}
	chainID, err := core.ParseChainIDHex(req.ChainIDHex)
	if err != nil || chainID == 0 {
		return Result{}, "invalid_chain_id"
	}

	res.Address = addr
	res.HasAddress = true
	res.ChainID = chainID
	res.HasChainID = true

	switch op.Kind {
	case KindConnect:
		if req.TxHash != "" || req.BatchCallID != "" || len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		return res, ""

	case KindSwitch:
		if chainID != op.TargetChainID {
			return Result{}, "chain_mismatch"
		}
		if req.TxHash != "" || req.BatchCallID != "" || len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		return res, ""

	case KindSignTx, KindSignCall, KindDisableGrant:
		if addr != expectedFrom {
			return Result{}, "signer_mismatch"
		}
		if chainID != op.TargetChainID {
			return Result{}, "chain_mismatch"
		}
		txHash, ok := parseTxHashHex(req.TxHash)
		if !ok {
			return Result{}, "invalid_tx_hash"
		}
		if req.BatchCallID != "" || len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		signed := &SignTxResult{
			TxHash:  txHash,
			From:    addr,
			ChainID: chainID,
		}
		switch op.Kind {
		case KindSignCall:
			res.SignCall = signed
		case KindDisableGrant:
			res.DisableGrant = signed
		default:
			res.SignTx = signed
		}
		return res, ""

	case KindSendBatch, KindSendCalls:
		if addr != expectedFrom {
			return Result{}, "signer_mismatch"
		}
		if chainID != op.TargetChainID {
			return Result{}, "chain_mismatch"
		}
		if !validBatchCallID(req.BatchCallID) {
			return Result{}, "invalid_batch_call_id"
		}
		txHash, ok := parseTxHashHex(req.TxHash)
		if !ok {
			return Result{}, "invalid_tx_hash"
		}
		if len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		sent := &SendBatchResult{
			BatchCallID: req.BatchCallID,
			TxHash:      txHash,
			From:        addr,
			ChainID:     chainID,
		}
		if op.Kind == KindSendCalls {
			res.SendCalls = sent
		} else {
			res.SendBatch = sent
		}
		return res, ""

	case KindRequestGrant:
		if addr != expectedFrom {
			return Result{}, "signer_mismatch"
		}
		if chainID != op.TargetChainID {
			return Result{}, "chain_mismatch"
		}
		if req.TxHash != "" || req.BatchCallID != "" {
			return Result{}, "unexpected_wallet_fields"
		}
		compact, ok := compactGrantJSON(req.RawGrantJSON)
		if !ok {
			return Result{}, "invalid_grant_json"
		}
		res.RequestGrant = &RequestGrantResult{
			RawGrantJSON: compact,
			From:         addr,
			ChainID:      chainID,
		}
		return res, ""

	default:
		return Result{}, "invalid_status"
	}
}

var (
	sessionRequestKeys = map[string]bool{"token": true}
	resultRequestKeys  = map[string]bool{
		"operationId": true, "status": true, "address": true,
		"chainIdHex": true, "providerName": true, "errorCode": true,
	}
	signTxResultKeys = map[string]bool{
		"operationId": true, "status": true, "address": true,
		"chainIdHex": true, "providerName": true, "errorCode": true,
		"errorMessage": true, "txHash": true,
	}
	sendBatchResultKeys = map[string]bool{
		"operationId": true, "status": true, "address": true,
		"chainIdHex": true, "providerName": true, "errorCode": true,
		"errorMessage": true, "batchCallId": true, "txHash": true,
	}
	requestGrantResultKeys = map[string]bool{
		"operationId": true, "status": true, "address": true,
		"chainIdHex": true, "providerName": true, "errorCode": true,
		"rawGrantJson": true,
	}
)

func resultKeysForKind(kind OperationKind) map[string]bool {
	switch kind {
	case KindSignTx, KindSignCall, KindDisableGrant:
		return signTxResultKeys
	case KindSendBatch, KindSendCalls:
		return sendBatchResultKeys
	case KindRequestGrant:
		return requestGrantResultKeys
	case KindRailgun:
		return railgunResultKeys
	default:
		return resultRequestKeys
	}
}

// checkExactKeys rejects a top-level JSON object whose keys repeat or differ in case from
// the allowed set. encoding/json alone matches keys case-insensitively and keeps the last
// duplicate, so {"status":"ok","Status":"rejected"} would decode as rejected.
func checkExactKeys(raw []byte, allowed map[string]bool) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, len(allowed))
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok || !allowed[key] || seen[key] {
			return false
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	return true
}

func decodeStrictJSON(w http.ResponseWriter, body io.ReadCloser, maxBytes int64, dst any, allowedKeys map[string]bool) (int, string) {
	defer func() { _ = body.Close() }()
	limited := http.MaxBytesReader(w, body, maxBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "body_too_large"
		}
		return http.StatusBadRequest, "invalid_body"
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return http.StatusBadRequest, "empty_body"
	}

	if !checkExactKeys(raw, allowedKeys) {
		return http.StatusBadRequest, "invalid_json"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return http.StatusBadRequest, "invalid_json"
	}
	// Ensure zero trailing JSON tokens or garbage bytes.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return http.StatusBadRequest, "trailing_data"
	}
	return 0, ""
}

func isJSONContentType(ct string) bool {
	if strings.TrimSpace(ct) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func isHexToken64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func sanitizeProviderName(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxProviderNameLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// sanitizeWalletMessage keeps a short, printable copy of the wallet's own
// error text. It is shown to the user and stored next to the failed action.
func sanitizeWalletMessage(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > 300 {
		trimmed = trimmed[:300]
	}
	out := make([]rune, 0, len(trimmed))
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			out = append(out, ' ')
			continue
		}
		out = append(out, r)
	}
	return strings.TrimSpace(string(out))
}

func sanitizeErrorCode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > maxErrorCodeLen {
		trimmed = trimmed[:maxErrorCodeLen]
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return "provider_error"
		}
	}
	return trimmed
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func randomMatchingCode() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	var out [9]byte
	for i := 0; i < 4; i++ {
		out[i] = matchingAlphabet[int(raw[i])%len(matchingAlphabet)]
	}
	out[4] = '-'
	for i := 0; i < 4; i++ {
		out[5+i] = matchingAlphabet[int(raw[4+i])%len(matchingAlphabet)]
	}
	return string(out[:]), nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode_error")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
}
