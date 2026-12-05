package walletbridge

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"accesslayer/internal/core"
)

// Background Railgun engine (DA-54). A hidden in-app web view loads /engine and runs
// the Railgun engine for as long as the app runs. It keeps the private balance synced
// and builds shield and transfer transactions on request, so a private transfer does
// not start with a sync. The page holds the viewing key for its lifetime; a spending key
// reaches it only inside one transfer command. It pulls commands from Go over a long
// poll and reaches the network only through the Railgun proxy routes.

const (
	engineNextWait        = 50 * time.Second
	engineStaleAfter      = 5 * time.Minute
	maxEngineReplyBytes   = 256 << 10 // a transact call carries a proof
	maxEngineStatusDetail = 400
	defaultEngineSync     = 5 * time.Minute
)

// enginePickup is how long a command may wait for the page to take it. A page busy with
// a long sync, or one that died, does not hold a command (and its keys) longer.
const enginePickup = 30 * time.Second

//go:embed embedded/engine.html
var engineHTML []byte

//go:embed embedded/engine.js
var engineJS []byte

// ErrEngineUnavailable means no background engine page is connected.
var ErrEngineUnavailable = errors.New("walletbridge: the background Railgun engine is not running")

// ErrEngineBusy means the engine did not take a command within enginePickup.
var ErrEngineBusy = errors.New("walletbridge: the background Railgun engine is busy")

// ErrEngineCommand means the engine could not carry out a command. Code says why.
type ErrEngineCommand struct{ Code string }

func (e *ErrEngineCommand) Error() string {
	return "walletbridge: railgun engine command failed: " + e.Code
}

// EngineRequest starts the background engine for one private wallet.
type EngineRequest struct {
	ChainID    core.ChainID
	WalletID   string // 64 lowercase hex
	ViewingKey [32]byte
	// SpendingKey is sent only when SpendingPublicKey is not known yet, so the engine can
	// report it once.
	SpendingKey       *[32]byte
	SpendingPublicKey string
	Tokens            []RailgunToken
	Proxy             RailgunProxy
	// SyncEvery is how often the engine syncs on its own (default 5 minutes).
	SyncEvery time.Duration
	// OnReport receives every sync result, asked for or periodic.
	OnReport func(context.Context, RailgunResult)
}

// EngineCommandKind names what Go asks the engine to do.
type EngineCommandKind string

const (
	EngineSync     EngineCommandKind = "sync"
	EngineShield   EngineCommandKind = "shield"
	EngineTransfer EngineCommandKind = "transfer"
	// EngineHistory asks for the wallet's private transaction history, decrypted by the
	// engine with the viewing key it already holds. It carries no keys and no amount.
	EngineHistory EngineCommandKind = "history"
)

// EngineCommand is one request to the engine.
type EngineCommand struct {
	Kind      EngineCommandKind
	Token     string // EIP-55 ERC-20, unless BaseToken
	BaseToken bool
	Amount    core.Units
	Recipient string // 0zk address, transfer only
	ShieldKey *[32]byte
	// SpendingKey is sent for a transfer and cleared once the page has it.
	SpendingKey *[32]byte
	// From is the public address that will sign; the engine needs it for a transfer's
	// gas estimate.
	From string
}

// EngineReply is the validated answer to a command.
type EngineReply struct {
	Result  RailgunResult        // sync fields
	Calls   []RailgunCall        // shield and transfer: the transactions for review
	History []RailgunHistoryItem // history: newest first
}

// EngineStatus is the engine's latest progress line.
type EngineStatus struct {
	Running   bool
	Syncing   bool
	Percent   int
	Detail    string
	LastSync  time.Time
	StartedAt time.Time
}

type engineCmd struct {
	id        string
	cmd       EngineCommand
	reply     chan engineAnswer
	delivered bool
}

type engineAnswer struct {
	reply EngineReply
	err   error
}

type engineState struct {
	req       EngineRequest
	bootstrap string
	session   string
	rs        *railgunState // proxy token and slots
	claimed   bool
	stopped   bool
	queue     []*engineCmd
	pending   map[string]*engineCmd
	wake      chan struct{}
	lastPoll  time.Time
	lastSync  time.Time
	syncBusy  bool
	percent   int
	detail    string
	started   time.Time
}

func (e *engineState) wipe() {
	clear(e.req.ViewingKey[:])
	if e.req.SpendingKey != nil {
		clear(e.req.SpendingKey[:])
	}
	for _, c := range e.queue {
		wipeEngineCmd(c)
	}
}

func wipeEngineCmd(c *engineCmd) {
	if c.cmd.ShieldKey != nil {
		clear(c.cmd.ShieldKey[:])
	}
	if c.cmd.SpendingKey != nil {
		clear(c.cmd.SpendingKey[:])
	}
}

func validateEngineRequest(req EngineRequest) error {
	bad := func(why string) error { return fmt.Errorf("%w: engine %s", ErrInvalidRailgunRequest, why) }
	switch {
	case req.ChainID != core.Sepolia:
		return bad("chain")
	case len(req.WalletID) != 64 || !isLowerHex(req.WalletID):
		return bad("wallet id")
	case req.ViewingKey == ([32]byte{}) || req.Proxy == nil || req.OnReport == nil || len(req.Tokens) > maxRailgunTokens:
		return bad("keys, proxy or callback")
	case req.SpendingPublicKey == "" && req.SpendingKey == nil:
		return bad("spending public key")
	case req.SpendingPublicKey != "" && (len(req.SpendingPublicKey) != 128 || !isLowerHex(req.SpendingPublicKey)):
		return bad("spending public key")
	}
	for _, t := range req.Tokens {
		if t.Address.IsZero() || !validAssetSymbol(t.Symbol) || t.Decimals > 36 {
			return bad("token")
		}
	}
	return nil
}

// StartEngine registers a background engine and returns the URL the hidden web view
// loads. It replaces a previous engine.
func (b *Bridge) StartEngine(req EngineRequest) (string, error) {
	if err := validateEngineRequest(req); err != nil {
		return "", err
	}
	if req.SyncEvery <= 0 {
		req.SyncEvery = defaultEngineSync
	}
	var tokens [3]string
	for i := range tokens {
		t, err := randomHex(32)
		if err != nil {
			return "", fmt.Errorf("walletbridge: engine token entropy failed: %w", err)
		}
		tokens[i] = t
	}
	if req.SpendingKey != nil {
		k := *req.SpendingKey
		req.SpendingKey = &k
	}
	e := &engineState{
		req: req, bootstrap: tokens[0], session: tokens[1], pending: map[string]*engineCmd{},
		wake: make(chan struct{}, 1), started: b.clock(),
		rs: &railgunState{req: RailgunRequest{Proxy: req.Proxy}, proxyToken: tokens[2],
			rpcSlots: make(chan struct{}, maxRailgunRPCInFlight),
			poiSlots: make(chan struct{}, maxRailgunPOIInFlight),
			extSlots: make(chan struct{}, maxRailgunExternalInFlight)},
	}
	b.mu.Lock()
	if !b.available || b.closed {
		b.mu.Unlock()
		e.wipe()
		return "", ErrBridgeUnavailable
	}
	old := b.engine
	b.engine = e
	b.stopEngineLocked(old)
	b.mu.Unlock()
	return ExpectedOrigin + "/engine#" + e.bootstrap, nil
}

// StopEngine disconnects the background engine. Its page stops at its next poll.
func (b *Bridge) StopEngine() {
	b.mu.Lock()
	e := b.engine
	b.engine = nil
	b.stopEngineLocked(e)
	b.mu.Unlock()
}

func (b *Bridge) stopEngineLocked(e *engineState) {
	if e == nil || e.stopped {
		return
	}
	e.stopped = true
	for id, c := range e.pending {
		c.reply <- engineAnswer{err: ErrEngineUnavailable}
		delete(e.pending, id)
	}
	e.wipe()
	e.queue = nil
	select {
	case e.wake <- struct{}{}:
	default:
	}
	if c, ok := e.req.Proxy.(interface{ Close() error }); ok {
		go c.Close()
	}
}

func (b *Bridge) engineRunningLocked(e *engineState) bool {
	return e != nil && e.claimed && !e.stopped && b.clock().Sub(e.lastPoll) < engineStaleAfter
}

// EngineRunning reports whether a background engine page is connected and polling.
func (b *Bridge) EngineRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.engineRunningLocked(b.engine)
}

// EngineStatus returns the engine's state and latest progress line.
func (b *Bridge) EngineStatus() EngineStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.engine
	if e == nil {
		return EngineStatus{}
	}
	return EngineStatus{Running: b.engineRunningLocked(e), Syncing: e.syncBusy, Percent: e.percent, Detail: e.detail,
		LastSync: e.lastSync, StartedAt: e.started}
}

func validateEngineCommand(c EngineCommand) error {
	bad := func(why string) error { return fmt.Errorf("%w: engine command %s", ErrInvalidRailgunRequest, why) }
	switch c.Kind {
	case EngineSync:
		if c.ShieldKey != nil || c.SpendingKey != nil {
			return bad("sync carries no keys")
		}
		return nil
	case EngineHistory:
		if c.ShieldKey != nil || c.SpendingKey != nil || !c.Amount.IsZero() || c.Token != "" || c.Recipient != "" || c.From != "" || c.BaseToken {
			return bad("history carries nothing")
		}
		return nil
	case EngineShield:
		if c.ShieldKey == nil || c.SpendingKey != nil || c.Recipient != "" || c.BaseToken != (c.Token == "") {
			return bad("shield fields")
		}
	case EngineTransfer:
		if c.SpendingKey == nil || c.ShieldKey != nil || c.BaseToken || c.Token == "" {
			return bad("transfer fields")
		}
		zk, err := core.ParseZkAddress(c.Recipient)
		if err != nil || (zk.ChainID != 0 && zk.ChainID != core.Sepolia) {
			return bad("recipient")
		}
		if from, err := parseStrictEIP55(c.From); err != nil || from.IsZero() {
			return bad("sender")
		}
	default:
		return bad("kind")
	}
	if c.Amount.IsZero() {
		return bad("amount")
	}
	if c.Token != "" {
		if tok, err := parseStrictEIP55(c.Token); err != nil || tok.IsZero() {
			return bad("token")
		}
	}
	return nil
}

// RunEngine sends one command to the background engine and waits for its reply. The
// keys in cmd are copied; the caller may clear its own when this returns.
func (b *Bridge) RunEngine(ctx context.Context, cmd EngineCommand) (EngineReply, error) {
	if err := validateEngineCommand(cmd); err != nil {
		return EngineReply{}, err
	}
	if cmd.ShieldKey != nil {
		k := *cmd.ShieldKey
		cmd.ShieldKey = &k
	}
	if cmd.SpendingKey != nil {
		k := *cmd.SpendingKey
		cmd.SpendingKey = &k
	}
	id, err := randomHex(16)
	if err != nil {
		return EngineReply{}, err
	}
	c := &engineCmd{id: id, cmd: cmd, reply: make(chan engineAnswer, 1)}
	b.mu.Lock()
	e := b.engine
	if !b.engineRunningLocked(e) {
		b.mu.Unlock()
		wipeEngineCmd(c)
		return EngineReply{}, ErrEngineUnavailable
	}
	e.queue = append(e.queue, c)
	e.pending[id] = c
	if cmd.Kind == EngineSync {
		e.syncBusy = true
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	b.mu.Unlock()

	wait := enginePickup
	if b.enginePickup > 0 {
		wait = b.enginePickup
	}
	pickup := time.NewTimer(wait)
	defer pickup.Stop()
	busy := false
loop:
	for {
		select {
		case a := <-c.reply:
			return a.reply, a.err
		case <-pickup.C:
			b.mu.Lock()
			delivered := c.delivered
			b.mu.Unlock()
			if !delivered {
				busy = true
				break loop
			}
		case <-ctx.Done():
			break loop
		case <-b.lifetime.Done():
			break loop
		}
	}
	b.mu.Lock()
	delete(e.pending, id)
	for i, q := range e.queue {
		if q == c {
			e.queue = append(e.queue[:i], e.queue[i+1:]...)
			break
		}
	}
	wipeEngineCmd(c)
	if busy && cmd.Kind == EngineSync {
		e.syncBusy = false
	}
	b.mu.Unlock()
	if busy {
		return EngineReply{}, ErrEngineBusy
	}
	if ctx.Err() != nil {
		return EngineReply{}, ctx.Err()
	}
	return EngineReply{}, ErrEngineUnavailable
}

func (b *Bridge) serveEngine(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/engine":
		b.serveStatic(w, r, "text/html; charset=utf-8", engineHTML)
	case "/engine.js":
		b.serveStatic(w, r, "application/javascript; charset=utf-8", engineJS)
	case "/engine/session":
		b.handleEngineSession(w, r)
	case "/engine/next":
		b.handleEngineNext(w, r)
	case "/engine/reply":
		b.handleEngineReply(w, r)
	case "/engine/status":
		b.handleEngineStatus(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "not_found")
	}
}

// enginePost checks method, origin and content type of an engine call.
func enginePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return false
	}
	if r.Header.Get("Origin") != ExpectedOrigin {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return false
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return false
	}
	return true
}

// engineFor returns the engine whose session token the request presents.
func (b *Bridge) engineForLocked(r *http.Request) *engineState {
	e := b.engine
	presented := r.Header.Get("X-Bridge-Session")
	if e == nil || e.stopped || !e.claimed || len(presented) != 64 ||
		subtle.ConstantTimeCompare([]byte(presented), []byte(e.session)) != 1 {
		return nil
	}
	return e
}

type engineSessionResponse struct {
	SessionToken         string                `json:"sessionToken"`
	ProxyToken           string                `json:"proxyToken"`
	WalletID             string                `json:"walletId"`
	ChainID              uint64                `json:"chainId"`
	ViewingKeyHex        string                `json:"viewingKeyHex"`
	SpendingKeyHex       string                `json:"spendingKeyHex,omitempty"`
	SpendingPublicKeyHex string                `json:"spendingPublicKeyHex,omitempty"`
	Tokens               []sessionRailgunToken `json:"tokens"`
}

func (b *Bridge) handleEngineSession(w http.ResponseWriter, r *http.Request) {
	if !enginePost(w, r) {
		return
	}
	var req sessionRequest
	if status, code := decodeStrictJSON(w, r.Body, 4096, &req, map[string]bool{"token": true}); status != 0 {
		writeJSONError(w, status, code)
		return
	}
	b.mu.Lock()
	e := b.engine
	if e == nil || e.stopped || e.claimed || len(req.Token) != 64 ||
		subtle.ConstantTimeCompare([]byte(req.Token), []byte(e.bootstrap)) != 1 {
		b.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid_session")
		return
	}
	e.claimed, e.bootstrap, e.lastPoll = true, "", b.clock()
	out := engineSessionResponse{
		SessionToken: e.session, ProxyToken: e.rs.proxyToken, WalletID: e.req.WalletID, ChainID: uint64(e.req.ChainID),
		ViewingKeyHex: hex.EncodeToString(e.req.ViewingKey[:]), SpendingPublicKeyHex: e.req.SpendingPublicKey,
		Tokens: []sessionRailgunToken{},
	}
	if e.req.SpendingKey != nil {
		out.SpendingKeyHex = hex.EncodeToString(e.req.SpendingKey[:])
		clear(e.req.SpendingKey[:])
		e.req.SpendingKey = nil
	}
	clear(e.req.ViewingKey[:])
	for _, t := range e.req.Tokens {
		out.Tokens = append(out.Tokens, sessionRailgunToken{Symbol: t.Symbol, Address: t.Address.Checksum(), Decimals: t.Decimals})
	}
	b.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

type engineCommandWire struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Token          string `json:"token,omitempty"`
	BaseToken      bool   `json:"baseToken,omitempty"`
	AmountHex      string `json:"amountHex,omitempty"`
	Recipient      string `json:"recipient,omitempty"`
	From           string `json:"from,omitempty"`
	ShieldKeyHex   string `json:"shieldKeyHex,omitempty"`
	SpendingKeyHex string `json:"spendingKeyHex,omitempty"`
}

// handleEngineNext hands the page its next command, waiting up to engineNextWait. When
// nothing is queued and a sync is due, it hands out a sync.
func (b *Bridge) handleEngineNext(w http.ResponseWriter, r *http.Request) {
	if !enginePost(w, r) {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(engineNextWait + 10*time.Second))
	timer := time.NewTimer(engineNextWait)
	defer timer.Stop()
	for {
		b.mu.Lock()
		e := b.engineForLocked(r)
		if e == nil {
			b.mu.Unlock()
			writeJSONError(w, http.StatusGone, "engine_stopped")
			return
		}
		e.lastPoll = b.clock()
		var c *engineCmd
		if len(e.queue) > 0 {
			c, e.queue = e.queue[0], e.queue[1:]
		} else if !e.syncBusy && b.clock().Sub(e.lastSync) >= e.req.SyncEvery {
			// A periodic sync: its reply goes to OnReport only.
			id, err := randomHex(16)
			if err == nil {
				c = &engineCmd{id: id, cmd: EngineCommand{Kind: EngineSync}, reply: make(chan engineAnswer, 1)}
				e.pending[id] = c
				e.syncBusy = true
			}
		}
		if c != nil {
			c.delivered = true
			out := engineCommandWire{ID: c.id, Kind: string(c.cmd.Kind), Token: c.cmd.Token, BaseToken: c.cmd.BaseToken,
				Recipient: c.cmd.Recipient, From: c.cmd.From}
			if !c.cmd.Amount.IsZero() {
				out.AmountHex = "0x" + c.cmd.Amount.BigInt().Text(16)
			}
			if c.cmd.ShieldKey != nil {
				out.ShieldKeyHex = hex.EncodeToString(c.cmd.ShieldKey[:])
			}
			if c.cmd.SpendingKey != nil {
				out.SpendingKeyHex = hex.EncodeToString(c.cmd.SpendingKey[:])
			}
			wipeEngineCmd(c)
			b.mu.Unlock()
			writeJSON(w, http.StatusOK, out)
			return
		}
		wake := e.wake
		b.mu.Unlock()
		select {
		case <-wake:
		case <-timer.C:
			writeJSON(w, http.StatusOK, engineCommandWire{Kind: "idle"})
			return
		case <-r.Context().Done():
			return
		case <-b.lifetime.Done():
			writeJSONError(w, http.StatusServiceUnavailable, "closing")
			return
		}
	}
}

type engineReplyWire struct {
	ID                string                 `json:"id"`
	Status            string                 `json:"status"`
	ErrorCode         string                 `json:"errorCode"`
	ZkAddress         string                 `json:"zkAddress"`
	SpendingPublicKey string                 `json:"spendingPublicKey"`
	Balances          []railgunResultBalance `json:"balances"`
	ScanComplete      bool                   `json:"scanComplete"`
	ScanPercent       *int                   `json:"scanPercent"`
	Calls             []railgunWireCall      `json:"calls"`
	History           []railgunHistoryWire   `json:"history"`
}

var engineReplyKeys = map[string]bool{
	"id": true, "status": true, "errorCode": true, "zkAddress": true, "spendingPublicKey": true, "balances": true,
	"scanComplete": true, "scanPercent": true, "calls": true, "history": true,
}

// validateEngineSync checks the sync fields of a reply against the engine's wallet.
func validateEngineSync(e *engineState, in engineReplyWire) (RailgunResult, string) {
	out := RailgunResult{Action: RailgunSync, ScanComplete: in.ScanComplete}
	zk, err := core.ParseZkAddress(in.ZkAddress)
	if err != nil || (zk.ChainID != 0 && zk.ChainID != core.Sepolia) {
		return out, "invalid_zk_address"
	}
	if len(in.SpendingPublicKey) != 128 || !isLowerHex(in.SpendingPublicKey) {
		return out, "invalid_spending_public_key"
	}
	if e.req.SpendingPublicKey != "" && in.SpendingPublicKey != e.req.SpendingPublicKey {
		return out, "spending_public_key_changed"
	}
	balances, ok := parseRailgunBalances(in.Balances, e.req.Tokens)
	if !ok {
		return out, "invalid_balances"
	}
	out.ZkAddress, out.SpendingPublicKey, out.Balances = in.ZkAddress, in.SpendingPublicKey, balances
	if in.ScanPercent != nil {
		if *in.ScanPercent < 0 || *in.ScanPercent > 100 {
			return out, "invalid_scan_percent"
		}
		out.ScanPercent = *in.ScanPercent
	}
	if in.ScanComplete {
		out.ScanPercent = 100
	}
	return out, ""
}

func (b *Bridge) handleEngineReply(w http.ResponseWriter, r *http.Request) {
	if !enginePost(w, r) {
		return
	}
	var in engineReplyWire
	if status, code := decodeStrictJSON(w, r.Body, maxEngineReplyBytes, &in, engineReplyKeys); status != 0 {
		writeJSONError(w, status, code)
		return
	}
	b.mu.Lock()
	e := b.engineForLocked(r)
	if e == nil {
		b.mu.Unlock()
		writeJSONError(w, http.StatusGone, "engine_stopped")
		return
	}
	c, ok := e.pending[in.ID]
	if !ok {
		b.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "unknown_command")
		return
	}
	delete(e.pending, in.ID)
	var ans engineAnswer
	var report *RailgunResult
	switch {
	case in.Status != "ok":
		ans.err = &ErrEngineCommand{Code: sanitizeErrorCode(in.ErrorCode)}
		if ans.err.(*ErrEngineCommand).Code == "" {
			ans.err = &ErrEngineCommand{Code: "engine_error"}
		}
	case c.cmd.Kind == EngineSync:
		res, code := validateEngineSync(e, in)
		if code != "" || len(in.Calls) != 0 {
			ans.err = &ErrEngineCommand{Code: "invalid_reply"}
			break
		}
		if e.req.SpendingPublicKey == "" {
			e.req.SpendingPublicKey = res.SpendingPublicKey
		}
		ans.reply = EngineReply{Result: res}
		report = &res
	case c.cmd.Kind == EngineHistory:
		items, ok := parseRailgunHistory(in.History)
		if !ok || len(in.Calls) != 0 || len(in.Balances) != 0 {
			ans.err = &ErrEngineCommand{Code: "invalid_reply"}
			break
		}
		ans.reply = EngineReply{History: items}
	default:
		calls, ok := parseRailgunCalls(in.Calls)
		if !ok || len(calls) < 1 || len(calls) > 2 || len(in.Balances) != 0 {
			ans.err = &ErrEngineCommand{Code: "invalid_reply"}
			break
		}
		ans.reply = EngineReply{Calls: calls}
	}
	if c.cmd.Kind == EngineSync {
		e.syncBusy = false
		if ans.err == nil && ans.reply.Result.ScanComplete {
			e.lastSync = b.clock()
		} else {
			// An unfinished or failed sync is retried at the next poll after a short pause.
			e.lastSync = b.clock().Add(-e.req.SyncEvery + time.Minute)
		}
		if ans.err == nil {
			e.percent = ans.reply.Result.ScanPercent
		}
	}
	onReport := e.req.OnReport
	b.mu.Unlock()
	c.reply <- ans
	if report != nil {
		ctx, cancel := context.WithTimeout(b.lifetime, resultCallbackTTL)
		onReport(ctx, *report)
		cancel()
	}
	if ans.err != nil && errors.Is(ans.err, ErrEngineUnavailable) {
		writeJSONError(w, http.StatusGone, "engine_stopped")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": ans.err == nil})
}

type engineStatusWire struct {
	ScanPercent int    `json:"scanPercent"`
	Detail      string `json:"detail"`
	// Log is one optional Railgun engine log or error line, for the diagnostics log.
	Log string `json:"log"`
}

// cleanEngineText drops control characters and caps s at maxEngineStatusDetail bytes.
func cleanEngineText(s string) string {
	s = strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, s)
	if len(s) > maxEngineStatusDetail {
		cut := maxEngineStatusDetail
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

func (b *Bridge) handleEngineStatus(w http.ResponseWriter, r *http.Request) {
	if !enginePost(w, r) {
		return
	}
	var in engineStatusWire
	if status, code := decodeStrictJSON(w, r.Body, 4096, &in, map[string]bool{"scanPercent": true, "detail": true, "log": true}); status != 0 {
		writeJSONError(w, status, code)
		return
	}
	detail := cleanEngineText(in.Detail)
	b.mu.Lock()
	e := b.engineForLocked(r)
	if e == nil {
		b.mu.Unlock()
		writeJSONError(w, http.StatusGone, "engine_stopped")
		return
	}
	if in.ScanPercent >= 0 && in.ScanPercent <= 100 {
		e.percent = in.ScanPercent
	}
	e.detail = detail
	e.lastPoll = b.clock()
	b.mu.Unlock()
	if line := cleanEngineText(in.Log); line != "" && b.cfg.OnEngineLog != nil {
		b.cfg.OnEngineLog(line)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
