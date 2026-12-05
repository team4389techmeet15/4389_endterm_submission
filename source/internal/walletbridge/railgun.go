package walletbridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/core"
)

// Railgun operations (DA-52). The page runs the Railgun engine; Go hands it the key
// material one operation needs, forwards its network traffic through RailgunProxy, and
// decodes and confirms every transaction (RailgunRequest.Review) before the page may ask
// the wallet to sign it.

// KindRailgun is a Railgun sync, shield or private transfer operation.
const KindRailgun OperationKind = "railgun"

// RailgunAction names what a railgun operation does.
type RailgunAction string

const (
	RailgunSync     RailgunAction = "sync"
	RailgunShield   RailgunAction = "shield"
	RailgunTransfer RailgunAction = "transfer"
	// RailgunSend sends transactions the background engine built and Go already
	// reviewed (DA-54). The page loads no engine; it only asks the wallet to sign.
	RailgunSend RailgunAction = "send"
)

const (
	maxRailgunRequestBytes   = 512 << 10 // JSON-RPC and GraphQL request bodies
	maxRailgunReviewBytes    = 512 << 10
	maxRailgunResultBytes    = 16 << 10
	maxRailgunTokens         = 8
	railgunProxyWriteTimeout = 5 * time.Minute
	// Concurrent proxied requests per operation, per route, since each buffers its whole
	// response. Routes have separate pools so that slow indexer or circuit downloads never
	// hold up the engine's block reads, which it abandons and retries after 5 seconds.
	maxRailgunRPCInFlight      = 16
	maxRailgunPOIInFlight      = 4
	maxRailgunExternalInFlight = 4
	railgunReviewTimeout       = 10 * time.Minute
	// RailgunOperationTTL is how long a railgun operation stays open. A sync scans
	// Railgun's history, and a shield or transfer also waits to be mined and then syncs,
	// so they get the bridge's maximum instead of the 5-minute default.
	RailgunOperationTTL = MaxOperationTTL
)

var (
	// ErrInvalidRailgunRequest indicates a malformed railgun operation request.
	ErrInvalidRailgunRequest = errors.New("walletbridge: invalid railgun request")
	// ErrRailgunDenied is returned by a RailgunProxy to refuse a request.
	ErrRailgunDenied = errors.New("walletbridge: railgun request denied")
)

// RailgunToken is one listed token the page reports balances for.
type RailgunToken struct {
	Symbol   string
	Address  core.Address
	Decimals uint8
}

// RailgunCall is one transaction the page asks the wallet to send, as Go reviews it.
type RailgunCall struct {
	To    core.Address
	Data  []byte
	Value core.Units
}

// RailgunProxy forwards the page's network traffic. Implementations enforce method,
// host and path allow-lists and route through internal/egress.
type RailgunProxy interface {
	RPC(ctx context.Context, body []byte) ([]byte, error)
	POI(ctx context.Context, body []byte) ([]byte, error)
	// External forwards one request to an allow-listed host. It returns the response
	// content type and body.
	External(ctx context.Context, method, host, pathAndQuery string, body []byte) (string, []byte, error)
}

// RailgunRequest is a typed railgun operation.
type RailgunRequest struct {
	Action  RailgunAction
	ChainID core.ChainID
	// From is the connected wallet that signs and pays gas (shield, transfer).
	From     string
	WalletID string // 64 lowercase hex
	// ViewingKey is sent for every operation. SpendingKey is sent for a transfer, or
	// once with an empty SpendingPublicKey so the page can report the public key.
	ViewingKey        [32]byte
	SpendingKey       *[32]byte
	SpendingPublicKey string // 128 lowercase hex, or "" when not known yet
	ShieldKey         *[32]byte
	Token             string // EIP-55 ERC-20 for shield and transfer, unless BaseToken
	BaseToken         bool   // shield ETH through the relay adapt contract
	Amount            core.Units
	Recipient         string // 0zk address for a transfer
	Tokens            []RailgunToken
	// Calls are the reviewed transactions of a RailgunSend.
	Calls []RailgunCall
	Proxy RailgunProxy
	// Review decodes the page's transactions and asks the user. It runs on the review
	// request and may block on a native dialog.
	Review     func(ctx context.Context, calls []RailgunCall) (bool, error)
	BeforeOpen func(context.Context, Operation) error
}

// RailgunBalance is one token balance the page reported.
type RailgunBalance struct {
	Token     core.Address
	Spendable core.Units
	Total     core.Units
}

// RailgunResult is the validated outcome of a railgun operation.
type RailgunResult struct {
	Action            RailgunAction
	ZkAddress         string
	SpendingPublicKey string
	Balances          []RailgunBalance
	ScanComplete      bool
	// ScanPercent is how far the scan got, 0 to 100, for a sync.
	ScanPercent int
	TxHash      string
	BatchCallID string
}

type railgunState struct {
	req        RailgunRequest
	proxyToken string
	keysSent   bool
	reviewed   bool
	reviewUsed bool // set when the single review starts; never reset
	rpcSlots   chan struct{}
	poiSlots   chan struct{}
	extSlots   chan struct{}
}

func (s *railgunState) wipe() {
	clear(s.req.ViewingKey[:])
	if s.req.SpendingKey != nil {
		clear(s.req.SpendingKey[:])
	}
	if s.req.ShieldKey != nil {
		clear(s.req.ShieldKey[:])
	}
}

type sessionRailgunToken struct {
	Symbol   string `json:"symbol"`
	Address  string `json:"address"`
	Decimals uint8  `json:"decimals"`
}

type sessionRailgun struct {
	Action               RailgunAction         `json:"action"`
	From                 string                `json:"from"`
	ChainID              uint64                `json:"chainId"`
	WalletID             string                `json:"walletId"`
	ViewingKeyHex        string                `json:"viewingKeyHex"`
	SpendingKeyHex       string                `json:"spendingKeyHex,omitempty"`
	SpendingPublicKeyHex string                `json:"spendingPublicKeyHex,omitempty"`
	ShieldKeyHex         string                `json:"shieldKeyHex,omitempty"`
	Token                string                `json:"token,omitempty"`
	AmountHex            string                `json:"amountHex,omitempty"`
	BaseToken            bool                  `json:"baseToken,omitempty"`
	Recipient            string                `json:"recipient,omitempty"`
	Tokens               []sessionRailgunToken `json:"tokens"`
	Calls                []railgunWireCall     `json:"calls,omitempty"`
	ProxyToken           string                `json:"proxyToken"`
	DeadlineMs           int64                 `json:"deadlineMs"`
}

func validateRailgunRequest(req RailgunRequest) (core.Address, error) {
	bad := func(why string) (core.Address, error) {
		return core.Address{}, fmt.Errorf("%w: %s", ErrInvalidRailgunRequest, why)
	}
	if req.ChainID != core.Sepolia {
		return bad("Railgun runs on Sepolia only")
	}
	if req.Action == RailgunSend {
		from, err := parseStrictEIP55(req.From)
		if err != nil || from.IsZero() || req.Proxy == nil || len(req.Calls) < 1 || len(req.Calls) > 2 ||
			req.ViewingKey != ([32]byte{}) || req.SpendingKey != nil || req.ShieldKey != nil || req.Review != nil {
			return bad("send fields")
		}
		for _, c := range req.Calls {
			if c.To.IsZero() || len(c.Data) < 4 || len(c.Data) > maxRailgunReviewBytes/2 {
				return bad("send call")
			}
		}
		return from, nil
	}
	if len(req.Calls) != 0 {
		return bad("calls belong to a send")
	}
	if len(req.WalletID) != 64 || strings.ToLower(req.WalletID) != req.WalletID || !isHexToken64(req.WalletID) {
		return bad("wallet id")
	}
	if req.ViewingKey == ([32]byte{}) || req.Proxy == nil || len(req.Tokens) > maxRailgunTokens {
		return bad("keys, proxy or tokens")
	}
	if req.SpendingPublicKey != "" && (len(req.SpendingPublicKey) != 128 || !isLowerHex(req.SpendingPublicKey)) {
		return bad("spending public key")
	}
	if req.SpendingPublicKey == "" && req.SpendingKey == nil {
		return bad("a spending key is needed once to learn the spending public key")
	}
	for _, t := range req.Tokens {
		if t.Address.IsZero() || !validAssetSymbol(t.Symbol) || t.Decimals > 36 {
			return bad("token")
		}
	}
	switch req.Action {
	case RailgunSync:
		if req.ShieldKey != nil || req.Review != nil {
			return bad("sync carries no shield key or review")
		}
		return core.Address{}, nil
	case RailgunShield, RailgunTransfer:
	default:
		return bad("action")
	}
	from, err := parseStrictEIP55(req.From)
	if err != nil || from.IsZero() || req.Amount.IsZero() || req.Review == nil {
		return bad("sender, amount or review")
	}
	if req.Action == RailgunShield {
		if req.ShieldKey == nil || req.SpendingKey != nil || req.Recipient != "" {
			return bad("shield fields")
		}
		if req.BaseToken != (req.Token == "") {
			return bad("shield asset")
		}
	} else {
		if req.SpendingKey == nil || req.ShieldKey != nil || req.BaseToken || req.Token == "" {
			return bad("transfer fields")
		}
		zk, err := core.ParseZkAddress(req.Recipient)
		if err != nil || (zk.ChainID != 0 && zk.ChainID != core.Sepolia) {
			return bad("recipient")
		}
	}
	if req.Token != "" {
		if tok, err := parseStrictEIP55(req.Token); err != nil || tok.IsZero() {
			return bad("token address")
		}
	}
	return from, nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// StartRailgun validates a railgun operation and opens the bridge for it.
func (b *Bridge) StartRailgun(ctx context.Context, browserBundleID string, req RailgunRequest) (Operation, error) {
	from, err := validateRailgunRequest(req)
	if err != nil {
		return Operation{}, err
	}
	token, err := randomHex(32)
	if err != nil {
		return Operation{}, fmt.Errorf("walletbridge: proxy token entropy failed: %w", err)
	}
	// The bridge owns its key copies: the caller may clear its own as soon as this returns.
	if req.SpendingKey != nil {
		k := *req.SpendingKey
		req.SpendingKey = &k
	}
	if req.ShieldKey != nil {
		k := *req.ShieldKey
		req.ShieldKey = &k
	}
	req.Calls = append([]RailgunCall(nil), req.Calls...)
	state := &railgunState{req: req, proxyToken: token,
		rpcSlots: make(chan struct{}, maxRailgunRPCInFlight),
		poiSlots: make(chan struct{}, maxRailgunPOIInFlight),
		extSlots: make(chan struct{}, maxRailgunExternalInFlight)}
	// Go reviewed a send's calls before it started.
	state.reviewed = req.Action == RailgunSend
	return b.startOperationWith(ctx, browserBundleID, KindRailgun, req.ChainID, from, req.BeforeOpen, func(e *activeOp) {
		e.railgun = state
		e.op.ExpiresAt = b.clock().Add(RailgunOperationTTL)
	})
}

// session builds the page payload. The keys go out once; then the bridge clears its
// arrays. The hex strings in the response stay on the heap until garbage collection.
func (s *railgunState) session(deadline time.Time) *sessionRailgun {
	r := &s.req
	out := &sessionRailgun{
		Action: r.Action, From: r.From, ChainID: uint64(r.ChainID), WalletID: r.WalletID,
		SpendingPublicKeyHex: r.SpendingPublicKey, Token: r.Token, BaseToken: r.BaseToken, Recipient: r.Recipient,
		ProxyToken: s.proxyToken, DeadlineMs: deadline.UnixMilli(), Tokens: []sessionRailgunToken{},
	}
	if r.Action == RailgunSend {
		// A send carries the reviewed calls and no keys.
		out.Calls = wireCalls(r.Calls)
		s.keysSent = true
	}
	if !s.keysSent {
		out.ViewingKeyHex = hex.EncodeToString(r.ViewingKey[:])
		if r.SpendingKey != nil {
			out.SpendingKeyHex = hex.EncodeToString(r.SpendingKey[:])
		}
		if r.ShieldKey != nil {
			out.ShieldKeyHex = hex.EncodeToString(r.ShieldKey[:])
		}
		s.keysSent = true
		s.wipe()
	}
	if !r.Amount.IsZero() {
		out.AmountHex = "0x" + r.Amount.BigInt().Text(16)
	}
	for _, t := range r.Tokens {
		out.Tokens = append(out.Tokens, sessionRailgunToken{Symbol: t.Symbol, Address: t.Address.Checksum(), Decimals: t.Decimals})
	}
	return out
}

func (b *Bridge) serveRailgunJS(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
	b.serveStatic(w, r, "application/javascript; charset=utf-8", railgunJS)
}

// handleRailgunProxy serves /railgun/p/<proxyToken>/<route>. The token is per operation
// and valid only after the page claimed the session and until the result arrives.
func (b *Bridge) handleRailgunProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/railgun/p/")
	token, route, ok := strings.Cut(rest, "/")
	if !ok || !isHexToken64(token) {
		writeJSONError(w, http.StatusNotFound, "not_found")
		return
	}
	if orig := r.Header.Get("Origin"); orig != "" && orig != ExpectedOrigin {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	b.mu.Lock()
	entry := b.active
	if entry != nil && b.clock().After(entry.op.ExpiresAt) {
		b.clearActiveLocked()
		entry = nil
	}
	var state *railgunState
	switch {
	case entry != nil && entry.railgun != nil && entry.sessionIssued && !entry.resultConsumed &&
		subtle.ConstantTimeCompare([]byte(token), []byte(entry.railgun.proxyToken)) == 1:
		state = entry.railgun
	case b.engine != nil && b.engine.claimed && !b.engine.stopped &&
		subtle.ConstantTimeCompare([]byte(token), []byte(b.engine.rs.proxyToken)) == 1:
		// The background engine (DA-54) uses the same routes, except the review: Go
		// reviews the engine's transactions itself. Its traffic also shows it is alive
		// while a long sync keeps it from polling.
		state, entry = b.engine.rs, nil
		b.engine.lastPoll = b.clock()
	default:
		b.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid_session")
		return
	}
	proxy := state.req.Proxy
	b.mu.Unlock()
	if state.req.Action == RailgunSend && route != "rpc" {
		// A send only polls its receipt.
		writeJSONError(w, http.StatusForbidden, "denied")
		return
	}
	// Wait for a slot of the route's pool rather than fail: the engine issues requests in
	// parallel. The review holds no slot: it waits on the user, not the network.
	var slots chan struct{}
	switch {
	case route == "rpc":
		slots = state.rpcSlots
	case route == "poi":
		slots = state.poiSlots
	case strings.HasPrefix(route, "x/"):
		slots = state.extSlots
	}
	if slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-r.Context().Done():
			return
		case <-b.lifetime.Done():
			writeJSONError(w, http.StatusServiceUnavailable, "closing")
			return
		}
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(railgunProxyWriteTimeout))
	ctx, cancel := context.WithTimeout(r.Context(), railgunProxyWriteTimeout)
	defer cancel()
	stop := context.AfterFunc(b.lifetime, cancel)
	defer stop()

	switch {
	case route == "rpc" || route == "poi":
		if r.Method != http.MethodPost || !isJSONContentType(r.Header.Get("Content-Type")) {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRailgunRequestBytes+1))
		if err != nil || len(body) > maxRailgunRequestBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large")
			return
		}
		var out []byte
		upstream := time.Now()
		if route == "rpc" {
			out, err = proxy.RPC(ctx, body)
		} else {
			out, err = proxy.POI(ctx, body)
		}
		// The page's sync status tells a slow RPC from a request that waited for a slot.
		w.Header().Set("X-Upstream-Ms", strconv.FormatInt(time.Since(upstream).Milliseconds(), 10))
		writeProxied(w, "application/json", out, err)
	case route == "review" && entry != nil:
		b.handleRailgunReview(w, r, entry, state, rc)
	case strings.HasPrefix(route, "x/"):
		host, path, _ := strings.Cut(strings.TrimPrefix(route, "x/"), "/")
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRailgunRequestBytes+1))
		if err != nil || len(body) > maxRailgunRequestBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large")
			return
		}
		pathAndQuery := "/" + path
		if r.URL.RawQuery != "" {
			pathAndQuery += "?" + r.URL.RawQuery
		}
		ct, out, err := proxy.External(ctx, r.Method, host, pathAndQuery, body)
		writeProxied(w, ct, out, err)
	default:
		writeJSONError(w, http.StatusNotFound, "not_found")
	}
}

func writeProxied(w http.ResponseWriter, contentType string, body []byte, err error) {
	if errors.Is(err, ErrRailgunDenied) {
		writeJSONError(w, http.StatusForbidden, "denied")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_failed")
		return
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type railgunWireCall struct {
	To       string `json:"to"`
	Data     string `json:"data"`
	ValueHex string `json:"valueHex"`
}

type railgunReviewRequest struct {
	Calls []railgunWireCall `json:"calls"`
}

// parseRailgunCalls decodes the page's transactions: 0x-prefixed hex calldata and value.
func parseRailgunCalls(in []railgunWireCall) ([]RailgunCall, bool) {
	calls := make([]RailgunCall, len(in))
	for i, c := range in {
		to, err := core.ParseAddress(c.To)
		data, derr := hex.DecodeString(strings.TrimPrefix(c.Data, "0x"))
		v, ok := new(big.Int).SetString(strings.TrimPrefix(c.ValueHex, "0x"), 16)
		if err != nil || derr != nil || !strings.HasPrefix(c.Data, "0x") || !ok || !strings.HasPrefix(c.ValueHex, "0x") {
			return nil, false
		}
		value, err := core.UnitsFromBigInt(v)
		if err != nil {
			return nil, false
		}
		calls[i] = RailgunCall{To: to, Data: data, Value: value}
	}
	return calls, true
}

func wireCalls(calls []RailgunCall) []railgunWireCall {
	out := make([]railgunWireCall, len(calls))
	for i, c := range calls {
		out[i] = railgunWireCall{To: c.To.Checksum(), Data: "0x" + hex.EncodeToString(c.Data), ValueHex: "0x" + c.Value.BigInt().Text(16)}
	}
	return out
}

var railgunReviewKeys = map[string]bool{"calls": true}

func (b *Bridge) handleRailgunReview(w http.ResponseWriter, r *http.Request, entry *activeOp, state *railgunState, rc *http.ResponseController) {
	if r.Method != http.MethodPost || !isJSONContentType(r.Header.Get("Content-Type")) {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	_ = rc.SetWriteDeadline(time.Now().Add(railgunReviewTimeout))
	var req railgunReviewRequest
	if status, code := decodeStrictJSON(w, r.Body, maxRailgunReviewBytes, &req, railgunReviewKeys); status != 0 {
		writeJSONError(w, status, code)
		return
	}
	if len(req.Calls) < 1 || len(req.Calls) > 2 || state.req.Review == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_calls")
		return
	}
	calls, ok := parseRailgunCalls(req.Calls)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_calls")
		return
	}
	// One review per operation, whatever its outcome.
	b.mu.Lock()
	if b.active != entry || state.reviewUsed {
		b.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "review_used")
		return
	}
	state.reviewUsed = true
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(b.lifetime, railgunReviewTimeout)
	approved, err := state.req.Review(ctx, calls)
	cancel()

	b.mu.Lock()
	stillActive := b.active == entry
	if err == nil && approved && stillActive {
		state.reviewed = true
	}
	b.mu.Unlock()
	if err != nil || !stillActive {
		writeJSON(w, http.StatusOK, map[string]any{"approved": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approved": approved})
}

type railgunResultBalance struct {
	Token        string `json:"token"`
	SpendableHex string `json:"spendableHex"`
	TotalHex     string `json:"totalHex"`
}

func validateRailgunResult(state *railgunState, req resultRequest, res *Result) string {
	if res.Status != StatusOK {
		return ""
	}
	out := &RailgunResult{Action: state.req.Action, ScanComplete: req.ScanComplete}
	if state.req.Action == RailgunSend {
		// A send reports only its transaction; balances come from the background engine.
		if req.ZkAddress != "" || req.SpendingPublicKey != "" || len(req.Balances) > 0 || req.ScanComplete || req.ScanPercent != nil {
			return "unexpected_fields"
		}
		if code := validateRailgunTx(state, req, out); code != "" {
			return code
		}
		res.Railgun = out
		return ""
	}
	zk, err := core.ParseZkAddress(req.ZkAddress)
	if err != nil || (zk.ChainID != 0 && zk.ChainID != core.Sepolia) {
		return "invalid_zk_address"
	}
	out.ZkAddress = req.ZkAddress
	if len(req.SpendingPublicKey) != 128 || !isLowerHex(req.SpendingPublicKey) {
		return "invalid_spending_public_key"
	}
	if state.req.SpendingPublicKey != "" && req.SpendingPublicKey != state.req.SpendingPublicKey {
		return "spending_public_key_changed"
	}
	out.SpendingPublicKey = req.SpendingPublicKey
	balances, ok := parseRailgunBalances(req.Balances, state.req.Tokens)
	if !ok {
		return "invalid_balances"
	}
	out.Balances = balances
	if req.ScanPercent != nil {
		if *req.ScanPercent < 0 || *req.ScanPercent > 100 {
			return "invalid_scan_percent"
		}
		out.ScanPercent = *req.ScanPercent
	}
	if req.ScanComplete {
		out.ScanPercent = 100
	}
	if state.req.Action == RailgunSync {
		if req.TxHash != "" || req.BatchCallID != "" {
			return "unexpected_tx"
		}
	} else if code := validateRailgunTx(state, req, out); code != "" {
		return code
	}
	res.Railgun = out
	return ""
}

// validateRailgunTx checks the transaction of a shield, transfer or send result.
func validateRailgunTx(state *railgunState, req resultRequest, out *RailgunResult) string {
	{
		// A transaction result is accepted only after Go reviewed and the user approved.
		if !state.reviewed {
			return "not_reviewed"
		}
		// A batch is an ERC-20 shield (approve and shield), built here or by the engine.
		batchOK := (state.req.Action == RailgunShield && !state.req.BaseToken) ||
			(state.req.Action == RailgunSend && len(state.req.Calls) == 2)
		switch {
		case req.TxHash != "" && req.BatchCallID == "":
			if len(req.TxHash) != 66 || !strings.HasPrefix(req.TxHash, "0x") || !isLowerHexOrMixed(req.TxHash[2:]) {
				return "invalid_tx_hash"
			}
			out.TxHash = strings.ToLower(req.TxHash)
		case req.BatchCallID != "" && batchOK:
			// The page waits for the batch and then also reports its mined transaction.
			if len(req.BatchCallID) > 256 || !printableASCII(req.BatchCallID) {
				return "invalid_batch_id"
			}
			if req.TxHash != "" {
				if len(req.TxHash) != 66 || !strings.HasPrefix(req.TxHash, "0x") || !isLowerHexOrMixed(req.TxHash[2:]) {
					return "invalid_tx_hash"
				}
				out.TxHash = strings.ToLower(req.TxHash)
			}
			out.BatchCallID = req.BatchCallID
		default:
			return "missing_tx"
		}
	}
	return ""
}

// parseRailgunBalances accepts balances only for the listed tokens, spendable <= total.
func parseRailgunBalances(in []railgunResultBalance, tokens []RailgunToken) ([]RailgunBalance, bool) {
	allowed := map[core.Address]bool{}
	for _, t := range tokens {
		allowed[t.Address] = true
	}
	if len(in) > maxRailgunTokens {
		return nil, false
	}
	var out []RailgunBalance
	for _, bal := range in {
		tok, err := core.ParseAddress(bal.Token)
		sp, ok1 := parseHexUnits(bal.SpendableHex)
		tot, ok2 := parseHexUnits(bal.TotalHex)
		if err != nil || !allowed[tok] || !ok1 || !ok2 || sp.Cmp(tot) > 0 {
			return nil, false
		}
		out = append(out, RailgunBalance{Token: tok, Spendable: sp, Total: tot})
	}
	return out, true
}

func parseHexUnits(s string) (core.Units, bool) {
	if !strings.HasPrefix(s, "0x") || len(s) < 3 || len(s) > 66 {
		return core.Units{}, false
	}
	v, ok := new(big.Int).SetString(s[2:], 16)
	if !ok {
		return core.Units{}, false
	}
	u, err := core.UnitsFromBigInt(v)
	return u, err == nil
}

func isLowerHexOrMixed(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

var railgunResultKeys = map[string]bool{
	"operationId": true, "status": true, "address": true, "chainIdHex": true, "providerName": true, "errorCode": true,
	"txHash": true, "batchCallId": true, "zkAddress": true, "spendingPublicKey": true, "balances": true, "scanComplete": true, "scanPercent": true,
}

// validateRailgunResultRequest checks a railgun result. A sync carries no wallet fields;
// a shield or transfer that succeeded must come from the expected signer on Sepolia.
func validateRailgunResultRequest(op Operation, expectedFrom core.Address, state *railgunState, req resultRequest) (Result, string) {
	status := ResultStatus(req.Status)
	switch status {
	case StatusOK, StatusRejected, StatusNoProvider, StatusError:
	default:
		return Result{}, "invalid_status"
	}
	if state == nil || len(bytes.TrimSpace(req.RawGrantJSON)) > 0 {
		return Result{}, "unexpected_wallet_fields"
	}
	res := Result{
		OperationID: op.OperationID, Kind: op.Kind, Status: status, TargetChainID: op.TargetChainID,
		ProviderName: sanitizeProviderName(req.ProviderName), ErrorCode: sanitizeErrorCode(req.ErrorCode),
	}
	if status != StatusOK {
		if req.TxHash != "" || req.BatchCallID != "" || req.ZkAddress != "" || len(req.Balances) > 0 {
			return Result{}, "unexpected_wallet_fields"
		}
		return res, ""
	}
	if state.req.Action == RailgunSync {
		if req.Address != "" || req.ChainIDHex != "" {
			return Result{}, "unexpected_wallet_fields"
		}
	} else {
		addr, err := core.ParseAddress(req.Address)
		if err != nil || addr != expectedFrom {
			return Result{}, "signer_mismatch"
		}
		chainID, err := core.ParseChainIDHex(req.ChainIDHex)
		if err != nil || chainID != op.TargetChainID {
			return Result{}, "chain_mismatch"
		}
		res.Address, res.HasAddress, res.ChainID, res.HasChainID = addr, true, chainID, true
	}
	if code := validateRailgunResult(state, req, &res); code != "" {
		return Result{}, code
	}
	return res, ""
}

// railgunResultBody is the result body limit for a railgun operation, or 0 for others.
func railgunResultBody(kind OperationKind) int64 {
	if kind == KindRailgun {
		return maxRailgunResultBytes
	}
	return 0
}
