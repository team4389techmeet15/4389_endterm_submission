package walletconnect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/core"
)

// Page does on the phone what the wallet bridge page does in a desktop browser
// (internal/walletbridge/web). The desktop bridge stays as it is: it validates each request,
// holds the one active operation, and checks every result before the app records it. Page
// is its client. It claims the operation with the bootstrap token, sends the request to the
// wallet app over WalletConnect instead of a browser extension, and posts the wallet's
// answer to /result, where the bridge checks it exactly as it checks the page's.
//
// Page calls the bridge's handler in memory, so nothing is sent over a socket.

// Wallet is a wallet app the user can pick. Scheme opens it; an empty Scheme opens the
// pairing link with the wc: scheme, which any WalletConnect wallet may claim.
type Wallet struct {
	ID     string
	Name   string
	Scheme string
}

// Wallets are the wallet apps offered. Their custom schemes open the app directly; a
// universal link would send the pairing key to a web server when the app is missing.
var Wallets = []Wallet{
	{ID: "io.metamask", Name: "MetaMask", Scheme: "metamask"},
	{ID: "me.rainbow", Name: "Rainbow", Scheme: "rainbow"},
	{ID: "com.trustwallet", Name: "Trust Wallet", Scheme: "trust"},
	{ID: "walletconnect", Name: "Another WalletConnect wallet"},
}

func walletByID(id string) (Wallet, bool) {
	for _, w := range Wallets {
		if w.ID == id {
			return w, true
		}
	}
	return Wallet{}, false
}

// pairLink is the link that hands the pairing to the wallet app.
func (w Wallet) pairLink(uri string) string {
	if w.Scheme == "" {
		return uri
	}
	return w.Scheme + "://wc?uri=" + url.QueryEscape(uri)
}

// The bridge's fixed loopback address (internal/walletbridge, ExpectedHost and
// ExpectedOrigin). Page only ever builds requests to it.
const (
	bridgeHost   = "127.0.0.1:42871"
	bridgeOrigin = "http://" + bridgeHost

	// operationTimeout bounds one operation, as the bridge's own operation TTL does.
	operationTimeout = 5 * time.Minute
	batchPolls       = 60
	batchPollEvery   = time.Second
	// batchPollTimeout bounds one status read, which waits while the wallet app is closed.
	batchPollTimeout    = 10 * time.Second
	capabilitiesTimeout = time.Minute
)

var (
	hexToken64 = regexp.MustCompile(`^[0-9a-f]{64}$`)
	txHashHex  = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
)

// PageConfig configures a Page.
type PageConfig struct {
	Client *Client
	// Bridge is the wallet bridge's HTTP handler (walletbridge.Bridge.Handler).
	Bridge http.Handler
	// Open opens a link in another app, and reports whether it did.
	Open func(link string) bool
	// Chains are the networks the pairing asks for.
	Chains   []core.ChainID
	Lifetime context.Context
}

// Page runs bridge operations against a WalletConnect wallet.
type Page struct {
	cfg PageConfig
}

// NewPage returns a Page.
func NewPage(cfg PageConfig) *Page {
	if cfg.Lifetime == nil {
		cfg.Lifetime = context.Background()
	}
	return &Page{cfg: cfg}
}

// OpenBridgeURL takes the place of the browser: it is walletbridge.Config.OpenURL. It
// starts the operation in the background and returns at once, as a browser does.
func (p *Page) OpenBridgeURL(_ context.Context, walletID, bridgeURL string) error {
	w, ok := walletByID(walletID)
	if !ok {
		return errors.New("walletconnect: unknown wallet app")
	}
	token, ok := strings.CutPrefix(bridgeURL, bridgeOrigin+"/#")
	if !ok || !hexToken64.MatchString(token) {
		return errors.New("walletconnect: unexpected bridge address")
	}
	go p.run(w, token)
	return nil
}

// session is the part of the bridge's /session reply that Page uses.
type session struct {
	OperationID   string `json:"operationId"`
	Kind          string `json:"kind"`
	TargetChainID uint64 `json:"targetChainId"`
	SessionToken  string `json:"sessionToken"`
	SignTx        *struct {
		From, To, ValueHex, DataHex, MaxFeePerGasHex string
	} `json:"signTx"`
	RequestGrant *grantSpec `json:"requestGrant"`
	SignCall     *callSpec  `json:"signCall"`
	DisableGrant *callSpec  `json:"disableGrant"`
	SendBatch    *batchSpec `json:"sendBatch"`
	SendCalls    *batchSpec `json:"sendCalls"`
}

type grantSpec struct {
	From, SessionSigner, PermissionType, Token, AllowanceHex, PeriodAmountHex, Justification string
	Recipients                                                                               []string
	PeriodSeconds, StartTime, Expiry                                                         uint64
	X402                                                                                     bool
}

type callSpec struct {
	From, To, ValueHex, DataHex, GasHex string
}

type batchSpec struct {
	From  string `json:"from"`
	Calls []struct {
		To, ValueHex, DataHex string
	} `json:"calls"`
}

// result is the body Page posts to /result. Its keys are the page's.
type result struct {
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
}

func (p *Page) run(w Wallet, token string) {
	ctx, cancel := context.WithTimeout(p.cfg.Lifetime, operationTimeout)
	defer cancel()
	var s session
	if p.post(ctx, "/session", "", map[string]string{"token": token}, &s) != nil || !hexToken64.MatchString(s.SessionToken) {
		return
	}
	res := p.perform(ctx, w, s)
	res.OperationID = s.OperationID
	// errorMessage is a key only some kinds accept.
	if s.Kind == "connect" || s.Kind == "switch" {
		res.ErrorMessage = ""
	}
	_ = p.post(ctx, "/result", s.SessionToken, res, nil)
}

// perform asks the wallet for what the operation needs and returns the page's result.
func (p *Page) perform(ctx context.Context, w Wallet, s session) result {
	chain := core.ChainID(s.TargetChainID)
	switch s.Kind {
	case "connect", "switch":
		return p.connect(ctx, w, chain, s.Kind == "switch")
	case "request_grant":
		if s.RequestGrant == nil {
			return failed("bad_session")
		}
		return p.requestGrant(ctx, w, chain, *s.RequestGrant)
	case "sign_tx":
		if s.SignTx == nil {
			return failed("bad_session")
		}
		tx := map[string]string{"to": s.SignTx.To, "value": s.SignTx.ValueHex}
		if s.SignTx.DataHex != "" && s.SignTx.DataHex != "0x" {
			tx["data"] = s.SignTx.DataHex
		}
		if s.SignTx.MaxFeePerGasHex != "" {
			tx["maxFeePerGas"] = s.SignTx.MaxFeePerGasHex
		}
		return p.send(ctx, w, chain, s.SignTx.From, tx)
	case "sign_call", "disable_grant":
		c := s.SignCall
		if s.Kind == "disable_grant" {
			c = s.DisableGrant
		}
		if c == nil {
			return failed("bad_session")
		}
		return p.send(ctx, w, chain, c.From, map[string]string{"to": c.To, "value": c.ValueHex, "data": c.DataHex, "gas": c.GasHex})
	case "send_batch", "send_calls":
		b := s.SendBatch
		if s.Kind == "send_calls" {
			b = s.SendCalls
		}
		if b == nil {
			return failed("bad_session")
		}
		return p.sendCalls(ctx, w, chain, *b)
	}
	// Railgun needs the desktop browser page.
	return failed("unsupported_on_mobile")
}

// requestGrant forwards the core-approved permission without allowing wallet adjustments.
func (p *Page) requestGrant(ctx context.Context, w Wallet, chain core.ChainID, g grantSpec) result {
	s, addr, bad := p.signer(ctx, w, chain, g.From)
	if bad != nil {
		return *bad
	}
	name := providerName(s, w)
	if !s.Supports("wallet_requestExecutionPermissions") {
		return result{Status: "error", ProviderName: name, ErrorCode: "permissions_unsupported"}
	}
	data := map[string]any{"startTime": g.StartTime}
	if strings.HasSuffix(g.PermissionType, "-allowance") {
		data["allowanceAmount"] = g.AllowanceHex
	} else {
		data["periodAmount"] = g.PeriodAmountHex
		data["periodDuration"] = g.PeriodSeconds
	}
	if g.Token != "" {
		data["tokenAddress"] = g.Token
	}
	if g.Justification != "" {
		data["justification"] = g.Justification
	}
	rules := []any{map[string]any{"type": "expiry", "data": map[string]any{"timestamp": g.Expiry}}}
	if !g.X402 || len(g.Recipients) != 0 {
		rules = append(rules, map[string]any{"type": "payee", "data": map[string]any{"addresses": g.Recipients}})
	}
	request := map[string]any{"chainId": chain.Hex(), "from": addr.Hex(), "to": g.SessionSigner, "permission": map[string]any{"type": g.PermissionType, "data": data, "isAdjustmentAllowed": false}, "rules": rules}
	raw, err := p.request(ctx, w, chain, "wallet_requestExecutionPermissions", []any{request})
	if err != nil {
		return walletFailure(err, name)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) || (trimmed[0] != '{' && trimmed[0] != '[') {
		return failed("invalid_grant_json")
	}
	return result{Status: "ok", Address: addr.Hex(), ChainIDHex: chain.Hex(), ProviderName: name, RawGrantJSON: raw}
}

func failed(code string) result { return result{Status: "error", ErrorCode: code} }

// ensureSession returns the paired wallet, pairing first when none is paired or when the
// paired wallet has no account on chain.
func (p *Page) ensureSession(ctx context.Context, w Wallet, chain core.ChainID) (Session, error) {
	if s, ok := p.cfg.Client.Session(); ok {
		if _, has := s.Address(chain); has || chain == 0 {
			return s, nil
		}
	}
	chains := p.cfg.Chains
	if chain != 0 && !containsChain(chains, chain) {
		chains = append(append([]core.ChainID{}, chains...), chain)
	}
	uri, wait, err := p.cfg.Client.Pair(ctx, chains)
	if err != nil {
		return Session{}, err
	}
	if !p.cfg.Open(w.pairLink(uri)) {
		return Session{}, errWalletMissing
	}
	return wait(ctx)
}

var errWalletMissing = errors.New("walletconnect: the wallet app did not open")

func containsChain(list []core.ChainID, c core.ChainID) bool {
	for _, x := range list {
		if x == c {
			return true
		}
	}
	return false
}

// connect reports the wallet's account. A switch reports the account on the target chain,
// because each WalletConnect request names its chain.
func (p *Page) connect(ctx context.Context, w Wallet, chain core.ChainID, isSwitch bool) result {
	s, err := p.ensureSession(ctx, w, chain)
	if err != nil {
		return sessionFailure(err, w)
	}
	res := result{Status: "ok", ProviderName: providerName(s, w)}
	if addr, ok := s.Address(chain); ok && chain != 0 {
		res.Address, res.ChainIDHex = addr.Hex(), chain.Hex()
		return res
	}
	if isSwitch {
		return result{Status: "unrecognized_chain", ProviderName: res.ProviderName, ErrorCode: "4902"}
	}
	first := strings.Split(s.Accounts[0], ":")
	id, _ := strconv.ParseUint(first[1], 10, 64)
	res.Address, res.ChainIDHex = first[2], core.ChainID(id).Hex()
	return res
}

func sessionFailure(err error, w Wallet) result {
	switch {
	case errors.Is(err, ErrRejected):
		return result{Status: "rejected", ProviderName: w.Name, ErrorCode: "4001"}
	case errors.Is(err, errWalletMissing):
		return result{Status: "no_provider", ProviderName: w.Name, ErrorCode: "no_provider"}
	}
	return result{Status: "error", ProviderName: w.Name, ErrorCode: "walletconnect_failed"}
}

func providerName(s Session, w Wallet) string {
	if s.PeerName != "" {
		return s.PeerName
	}
	return w.Name
}

// signer checks the RNS-25 guard of the desktop page: the approved sender is a connected
// account of the wallet on the target chain.
func (p *Page) signer(ctx context.Context, w Wallet, chain core.ChainID, from string) (Session, core.Address, *result) {
	s, err := p.ensureSession(ctx, w, chain)
	if err != nil {
		r := sessionFailure(err, w)
		return Session{}, core.Address{}, &r
	}
	addr, err := core.ParseAddress(from)
	if err != nil {
		r := failed("invalid_expected_signer")
		return Session{}, core.Address{}, &r
	}
	if !s.HasAccount(chain, addr) {
		r := result{Status: "error", ProviderName: providerName(s, w), ErrorCode: "signer_mismatch"}
		return Session{}, core.Address{}, &r
	}
	return s, addr, nil
}

// send asks the wallet to sign and send one reviewed transaction.
func (p *Page) send(ctx context.Context, w Wallet, chain core.ChainID, from string, tx map[string]string) result {
	s, addr, bad := p.signer(ctx, w, chain, from)
	if bad != nil {
		return *bad
	}
	name := providerName(s, w)
	tx["from"] = addr.Hex()
	tx["chainId"] = chain.Hex()
	raw, err := p.request(ctx, w, chain, "eth_sendTransaction", []any{tx})
	if err != nil {
		return walletFailure(err, name)
	}
	var hash string
	if json.Unmarshal(raw, &hash) != nil || !txHashHex.MatchString(hash) {
		return result{Status: "error", ProviderName: name, ErrorCode: "invalid_tx_hash"}
	}
	return result{Status: "ok", Address: addr.Hex(), ChainIDHex: chain.Hex(), TxHash: hash, ProviderName: name}
}

// sendCalls sends 2 to 10 reviewed calls as one atomic EIP-5792 batch, after the same
// capability check as the desktop page, and waits for the batch's transaction hash.
func (p *Page) sendCalls(ctx context.Context, w Wallet, chain core.ChainID, b batchSpec) result {
	s, addr, bad := p.signer(ctx, w, chain, b.From)
	if bad != nil {
		return *bad
	}
	name := providerName(s, w)
	unsupported := result{Status: "atomic_unsupported", ProviderName: name, ErrorCode: "atomic_unsupported"}
	if !s.Supports("wallet_sendCalls") || !s.Supports("wallet_getCallsStatus") || !s.Supports("wallet_getCapabilities") {
		return unsupported
	}
	// The wallet app answers only while it is open, so it is brought forward here too.
	capCtx, cancel := context.WithTimeout(ctx, capabilitiesTimeout)
	caps, err := p.request(capCtx, w, chain, "wallet_getCapabilities", []any{addr.Hex(), []string{chain.Hex()}})
	cancel()
	if err != nil || !atomicSupported(caps, chain.Hex()) {
		return unsupported
	}
	calls := make([]map[string]string, 0, len(b.Calls))
	for _, c := range b.Calls {
		call := map[string]string{"to": c.To, "value": c.ValueHex}
		if c.DataHex != "" && c.DataHex != "0x" {
			call["data"] = c.DataHex
		}
		calls = append(calls, call)
	}
	raw, err := p.request(ctx, w, chain, "wallet_sendCalls", []any{map[string]any{
		"version": "2.0.0", "chainId": chain.Hex(), "from": addr.Hex(), "atomicRequired": true, "calls": calls,
	}})
	if err != nil {
		return walletFailure(err, name)
	}
	id := batchID(raw)
	if id == "" {
		return result{Status: "error", ProviderName: name, ErrorCode: "invalid_batch_call_id"}
	}
	failCode := "batch_timeout"
	for range batchPolls {
		pollCtx, cancel := context.WithTimeout(ctx, batchPollTimeout)
		st, err := p.cfg.Client.Request(pollCtx, chain, "wallet_getCallsStatus", []any{id})
		cancel()
		if err == nil {
			state, hash, code := callsStatus(st)
			if state == "confirmed" {
				return result{Status: "ok", Address: addr.Hex(), ChainIDHex: chain.Hex(), BatchCallID: id, TxHash: hash, ProviderName: name}
			}
			if state == "failed" {
				failCode = code
				break
			}
		}
		select {
		case <-ctx.Done():
			return result{Status: "error", ProviderName: name, ErrorCode: failCode}
		case <-time.After(batchPollEvery):
		}
	}
	return result{Status: "error", ProviderName: name, ErrorCode: failCode}
}

// request sends a signing request and, once the relay holds it, brings the wallet app
// forward to show it.
func (p *Page) request(ctx context.Context, w Wallet, chain core.ChainID, method string, params any) (json.RawMessage, error) {
	return p.cfg.Client.RequestThen(ctx, chain, method, params, func() {
		if w.Scheme != "" {
			p.cfg.Open(w.Scheme + "://")
		}
	})
}

func walletFailure(err error, name string) result {
	var we *WalletError
	switch {
	case errors.As(err, &we) && we.Rejected():
		return result{Status: "rejected", ProviderName: name, ErrorCode: "4001"}
	case errors.As(err, &we):
		return result{Status: "error", ProviderName: name, ErrorCode: strconv.Itoa(we.Code), ErrorMessage: we.Message}
	case errors.Is(err, ErrMethodUnsupported):
		return result{Status: "error", ProviderName: name, ErrorCode: "method_unsupported"}
	}
	return result{Status: "error", ProviderName: name, ErrorCode: "walletconnect_failed"}
}

func atomicSupported(raw json.RawMessage, chainHex string) bool {
	var caps map[string]struct {
		Atomic *struct {
			Status string `json:"status"`
		} `json:"atomic"`
	}
	if json.Unmarshal(raw, &caps) != nil {
		return false
	}
	for k, v := range caps {
		if strings.EqualFold(k, chainHex) {
			return v.Atomic != nil && (v.Atomic.Status == "supported" || v.Atomic.Status == "ready")
		}
	}
	return false
}

func batchID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var o struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &o) != nil {
			return ""
		}
		s = o.ID
	}
	if len(s) == 0 || len(s) > 128 {
		return ""
	}
	return s
}

// callsStatus reads a wallet_getCallsStatus answer as the desktop page does.
func callsStatus(raw json.RawMessage) (state, hash, code string) {
	var st struct {
		Status   json.RawMessage `json:"status"`
		Receipts []struct {
			TransactionHash string `json:"transactionHash"`
		} `json:"receipts"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return "failed", "", "invalid_batch_status"
	}
	for _, r := range st.Receipts {
		if txHashHex.MatchString(r.TransactionHash) {
			hash = r.TransactionHash
			break
		}
	}
	var n int
	var s string
	switch {
	case json.Unmarshal(st.Status, &n) == nil:
		switch {
		case n == 100:
			return "pending", "", ""
		case n == 200 && hash != "":
			return "confirmed", hash, ""
		case n == 200:
			return "failed", "", "missing_batch_tx_hash"
		case n >= 400:
			return "failed", "", "batch_status_" + strconv.Itoa(n)
		}
	case json.Unmarshal(st.Status, &s) == nil:
		switch strings.ToUpper(s) {
		case "PENDING":
			return "pending", "", ""
		case "CONFIRMED":
			if hash != "" {
				return "confirmed", hash, ""
			}
			return "failed", "", "missing_batch_tx_hash"
		}
		return "failed", "", "batch_failed"
	}
	if hash != "" {
		return "confirmed", hash, ""
	}
	return "pending", "", ""
}

// post sends one request to the bridge's handler in memory and decodes its JSON reply.
func (p *Page) post(ctx context.Context, path, sessionToken string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, bridgeOrigin+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Host = bridgeHost
	req.Header.Set("Origin", bridgeOrigin)
	req.Header.Set("Content-Type", "application/json")
	if sessionToken != "" {
		req.Header.Set("X-Bridge-Session", sessionToken)
	}
	rec := &recorder{header: http.Header{}, status: http.StatusOK}
	p.cfg.Bridge.ServeHTTP(rec, req)
	if rec.status != http.StatusOK {
		return errors.New("walletconnect: the bridge refused " + path + ": " + strconv.Itoa(rec.status))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(rec.body.Bytes(), out)
}

// recorder is an in-memory http.ResponseWriter.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(code int)        { r.status = code }
