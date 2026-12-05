package app

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/flash"
	"accesslayer/internal/gmx"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
	"accesslayer/internal/xchain"
)

// watchFakeChain is an in-memory chain for the watcher: code and proxy slots per address,
// a head, approval logs, and eth_call answers.
type watchFakeChain struct {
	mu      sync.Mutex
	chain   uint64
	head    uint64
	slots   map[string]string // address|slot -> 32-byte word
	logs    []watch.Log
	calls   map[string]string // to|data prefix -> result
	callErr error
	calls_n int
	noCode  map[string]bool
}

func newWatchFakeChain(chain uint64) *watchFakeChain {
	return &watchFakeChain{chain: chain, head: 20_000, slots: map[string]string{}, calls: map[string]string{}, noCode: map[string]bool{}}
}

func (f *watchFakeChain) ChainID() uint64 { return f.chain }

func (f *watchFakeChain) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls_n++
	quote := func(s string) (json.RawMessage, error) { return json.Marshal(s) }
	switch method {
	case "eth_getBlockByNumber":
		n := f.head
		if tag := args[0].(string); tag != "latest" {
			n, _ = strconv.ParseUint(strings.TrimPrefix(tag, "0x"), 16, 64)
		}
		return json.Marshal(map[string]string{"number": "0x" + strconv.FormatUint(n, 16), "hash": fmt.Sprintf("0x%064x", n)})
	case "eth_getCode":
		if f.noCode[args[0].(string)] {
			return quote("0x")
		}
		return quote("0x6080604052")
	case "eth_getStorageAt":
		if w, ok := f.slots[args[0].(string)+"|"+args[1].(string)]; ok {
			return quote(w)
		}
		return quote("0x" + strings.Repeat("0", 64))
	case "eth_getLogs":
		q := args[0].(map[string]any)
		from, _ := strconv.ParseUint(strings.TrimPrefix(q["fromBlock"].(string), "0x"), 16, 64)
		to, _ := strconv.ParseUint(strings.TrimPrefix(q["toBlock"].(string), "0x"), 16, 64)
		// Like a real RPC, an address filter returns only those contracts' logs.
		want := map[string]bool{}
		switch a := q["address"].(type) {
		case string:
			want[strings.ToLower(a)] = true
		case []string:
			for _, x := range a {
				want[strings.ToLower(x)] = true
			}
		case []any:
			for _, x := range a {
				if s, ok := x.(string); ok {
					want[strings.ToLower(s)] = true
				}
			}
		}
		out := []watch.Log{}
		for _, l := range f.logs {
			n, _ := strconv.ParseUint(strings.TrimPrefix(l.BlockNumber, "0x"), 16, 64)
			if n >= from && n <= to && (len(want) == 0 || want[strings.ToLower(l.Address)]) {
				out = append(out, l)
			}
		}
		return json.Marshal(out)
	case "eth_call":
		if f.callErr != nil {
			return nil, f.callErr
		}
		m := args[0].(map[string]string)
		for k, v := range f.calls {
			if strings.HasPrefix(m["to"]+"|"+m["data"], k) {
				return quote(v)
			}
		}
		// Default: six zero words (no allowance, no Aave debt).
		return quote("0x" + strings.Repeat("0", 64*6))
	}
	return nil, fmt.Errorf("unexpected %s", method)
}

type watchTestEnv struct {
	h        *testHarness
	owner    core.Address
	sepolia  *watchFakeChain
	arbitrum *watchFakeChain
	gmx      []GMXPosition
	gmxErr   error
	lp       []LPPositionView
	ticks    map[uint32]int32
}

func newWatchTestEnv(t *testing.T) *watchTestEnv {
	t.Helper()
	h := newTestHarness(t)
	owner := core.Address{19: 0x42}
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(context.Background(), store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	// The fake chain serves made-up code, so the shipped baselines of the real contracts
	// are off here; TestFirstReadComparesWithTheShippedBaseline turns them back on.
	watchPinnedLookup = func(uint64, string) (watch.Baseline, bool) { return watch.Baseline{}, false }
	t.Cleanup(func() { watchPinnedLookup = pinnedBaseline })
	e := &watchTestEnv{h: h, owner: owner, sepolia: newWatchFakeChain(uint64(core.Sepolia)), arbitrum: newWatchFakeChain(xchain.ArbitrumSepolia), ticks: map[uint32]int32{}}
	// The user has not deployed a flash receiver.
	if receiver, err := flash.Create2Address(owner, flash.CreationCode()); err == nil {
		e.sepolia.noCode[receiver.LowerHex()] = true
	}
	h.api.watchSources = func(context.Context) []*watchChain {
		return []*watchChain{
			{chainID: uint64(core.Sepolia), name: "Ethereum Sepolia", source: e.sepolia, close: func() {}},
			{chainID: xchain.ArbitrumSepolia, name: "Arbitrum Sepolia", source: e.arbitrum, close: func() {}},
		}
	}
	h.api.watchGMX = func(context.Context) ([]GMXPosition, error) { return e.gmx, e.gmxErr }
	h.api.watchLP = func(context.Context) ([]LPPositionView, map[uint32]int32, error) { return e.lp, e.ticks, nil }
	return e
}

// pass runs one watcher pass after the chains' intervals and state rules are due.
func (e *watchTestEnv) pass(t *testing.T) {
	t.Helper()
	e.h.advance(5 * time.Minute)
	if err := e.h.api.runWatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *watchTestEnv) sepoliaStatus(t *testing.T) WatchChainStatus {
	t.Helper()
	st, err := e.h.api.GetWatchStatus(context.Background(), struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.Chains {
		if c.ChainID == uint64(core.Sepolia) {
			return c
		}
	}
	t.Fatal("no Sepolia status")
	return WatchChainStatus{}
}

func (e *watchTestEnv) open(t *testing.T) []store.WatchAlert {
	t.Helper()
	alerts, err := e.h.store.ListWatchAlerts(context.Background(), e.owner.Checksum(), true, 100)
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

func alertsOfKind(alerts []store.WatchAlert, kind string) []store.WatchAlert {
	var out []store.WatchAlert
	for _, a := range alerts {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func (e *watchTestEnv) watchNotices() []WatchAlertNotice {
	n := e.h.notifier
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []WatchAlertNotice
	for _, notice := range n.notices {
		if notice.Kind == watchAlertNotice {
			out = append(out, notice.Payload.(WatchAlertNotice))
		}
	}
	return out
}

// A changed implementation slot of a pinned contract raises one critical alert per venue it
// serves, holds each venue's Request* actions, and only a native confirmation lifts the
// hold, after which the new state is the baseline and a re-check stays quiet.
func TestWatcherIntegrityHoldsTheVenueUntilAcknowledged(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	targets := watchTargets(uint64(core.Sepolia))
	router := targets[0] // SwapRouter02: serves Uniswap and flash arbitrage
	if router.Name != "Uniswap SwapRouter02" || len(router.Venues) != 2 {
		t.Fatalf("first target = %+v", router)
	}

	e.pass(t) // records baselines, no alert
	if got := e.open(t); len(alertsOfKind(got, "contract_changed")) != 0 {
		t.Fatalf("the first pass alerted: %+v", got)
	}
	e.h.api.watchRT.integrityPos[uint64(core.Sepolia)] = 0
	e.sepolia.slots[router.Address.LowerHex()+"|"+watch.SlotImplementation] = "0x000000000000000000000000" + strings.Repeat("ee", 20)
	e.pass(t)

	changed := alertsOfKind(e.open(t), "contract_changed")
	if len(changed) != 2 || changed[0].Severity != "critical" || !strings.Contains(changed[0].Message, "proxy implementation") {
		t.Fatalf("change alerts = %+v", changed)
	}
	holds := map[string]bool{changed[0].HoldVenue: true, changed[1].HoldVenue: true}
	if !holds[venueUniswap] || !holds[venueFlash] {
		t.Fatalf("held venues = %v", holds)
	}
	if n := e.watchNotices(); len(n) < 2 {
		t.Fatalf("notices = %+v", n)
	}

	// Every Uniswap action is refused before any review.
	if _, err := e.h.api.RequestLPAction(ctx, LPActionRequest{Action: "collect", TokenID: "1"}); !isAPIError(err, "venue_changed") {
		t.Fatalf("RequestLPAction: %v", err)
	}
	if _, err := e.h.api.PrepareOrderFill(ctx, OrderIDRequest{ID: "x"}); !isAPIError(err, "venue_changed") {
		t.Fatalf("PrepareOrderFill: %v", err)
	}
	if _, err := e.h.api.RequestFlashArb(ctx, FlashArbRequest{}); !isAPIError(err, "venue_changed") {
		t.Fatalf("RequestFlashArb: %v", err)
	}
	// Other venues are unaffected.
	if err := e.h.api.checkVenueHold(ctx, venueLido, venueAave, venueGMX); err != nil {
		t.Fatalf("an unrelated venue is held: %v", err)
	}

	// A declined dialog keeps the hold; an accepted one lifts it and records the baseline.
	uni := changed[0]
	if uni.HoldVenue != venueUniswap {
		uni = changed[1]
	}
	e.h.prompter.mu.Lock()
	e.h.prompter.confirmAllow = false
	e.h.prompter.mu.Unlock()
	if _, err := e.h.api.AckWatchAlert(ctx, AckWatchAlertRequest{ID: uni.ID}); !isAPIError(err, "canceled") {
		t.Fatalf("declined ack: %v", err)
	}
	if err := e.h.api.checkVenueHold(ctx, venueUniswap); !isAPIError(err, "venue_changed") {
		t.Fatalf("hold after a declined ack: %v", err)
	}
	e.h.prompter.mu.Lock()
	e.h.prompter.confirmAllow = true
	e.h.prompter.mu.Unlock()
	if _, err := e.h.api.AckWatchAlert(ctx, AckWatchAlertRequest{ID: uni.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.api.checkVenueHold(ctx, venueUniswap); err != nil {
		t.Fatalf("hold after ack: %v", err)
	}
	if err := e.h.api.checkVenueHold(ctx, venueFlash); !isAPIError(err, "venue_changed") {
		t.Fatalf("flash should stay held until its own alert is acknowledged: %v", err)
	}
	b, _, _ := e.h.store.GetWatchBaseline(ctx, uint64(core.Sepolia), router.Address.LowerHex())
	if b.Impl != "0x"+strings.Repeat("ee", 20) {
		t.Fatalf("baseline after ack = %+v", b)
	}
	before := len(e.open(t))
	e.h.api.watchRT.integrityPos[uint64(core.Sepolia)] = 0
	e.pass(t)
	if after := len(e.open(t)); after != before {
		t.Fatalf("the accepted state alerted again: %d -> %d", before, after)
	}

	status, err := e.h.api.GetWatchStatus(ctx, struct{}{})
	if err != nil || len(status.Chains) != 2 || status.Chains[0].State != "up to date" || len(status.HeldVenues) != 1 || status.HeldVenues[0] != venueFlash {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func isAPIError(err error, code string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// An approval to a spender the app never uses raises one critical alert, a re-scan of the
// same logs adds none, and an approval to an app spender is quiet.
func TestWatcherApprovalsFlagUnknownSpendersOnce(t *testing.T) {
	e := newWatchTestEnv(t)
	tokens, spenders, _ := watchApprovalTokens()
	var known core.Address
	for s := range spenders {
		known = s
		break
	}
	unknown := core.Address{19: 0x99}
	logAt := func(spender core.Address, block uint64, value int64) watch.Log {
		return watch.Log{Address: tokens[0].LowerHex(), Topics: []string{watch.ApprovalTopic, watch.AddressTopic(e.owner), watch.AddressTopic(spender)},
			Data: fmt.Sprintf("0x%064x", value), BlockNumber: "0x" + strconv.FormatUint(block, 16), BlockHash: fmt.Sprintf("0x%064x", block),
			TxHash: fmt.Sprintf("0x%064x", block+1), LogIndex: "0x1"}
	}
	e.sepolia.logs = []watch.Log{logAt(unknown, 15_000, 1_000_000), logAt(known, 15_001, 5), logAt(unknown, 15_002, 0)}
	e.pass(t)
	got := alertsOfKind(e.open(t), "approval_unknown_spender")
	if len(got) != 1 || got[0].Severity != "critical" || got[0].HoldVenue != "" || !strings.Contains(got[0].Message, unknown.Checksum()) {
		t.Fatalf("approval alerts = %+v", got)
	}
	c, ok, _ := e.h.store.GetWatchCursor(context.Background(), uint64(core.Sepolia), "approvals", e.owner.Checksum())
	// The first scan backfills, bounded by MaxChunksPerPass chunks, so it stops just short
	// of the head and the chain reports "catching up" until the next pass.
	if !ok || c.NextBlock != e.sepolia.head-watch.ConfirmDepth || c.LastHash == "" {
		t.Fatalf("cursor = %+v %t", c, ok)
	}
	if st := e.sepoliaStatus(t); st.State != "catching up" {
		t.Fatalf("status after a bounded scan = %+v", st)
	}
	e.pass(t)
	if st := e.sepoliaStatus(t); st.State != "up to date" {
		t.Fatalf("status after catching up = %+v", st)
	}
	// Rewind the cursor: the same logs are scanned again and add nothing.
	if _, err := e.h.store.SaveWatchPass(context.Background(), store.WatchPass{Cursors: []store.WatchCursor{{ChainID: uint64(core.Sepolia), RuleID: "approvals", Owner: e.owner.Checksum(), NextBlock: 14_000}}}); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	if again := alertsOfKind(e.open(t), "approval_unknown_spender"); len(again) != 1 {
		t.Fatalf("re-scan duplicated alerts: %+v", again)
	}
}

// A failing RPC records the chain as degraded and moves no cursor; a rate limit doubles the
// chain's interval.
func TestWatcherDegradesAndBacksOffOnRPCErrors(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	e.sepolia.callErr = errors.New("HTTP 429 Too Many Requests")
	e.pass(t)
	status, _ := e.h.api.GetWatchStatus(ctx, struct{}{})
	var sep WatchChainStatus
	for _, c := range status.Chains {
		if c.ChainID == uint64(core.Sepolia) {
			sep = c
		}
	}
	if sep.State != "degraded" || !strings.Contains(sep.Error, "rate limit") || sep.IntervalSec != 60 {
		t.Fatalf("Sepolia status = %+v", sep)
	}
	if sep.Error != "" && strings.Contains(sep.Error, "http") {
		t.Fatalf("an error text leaked a URL: %q", sep.Error)
	}
}

// GMX health raises an alert when a position worsens, stays quiet while it holds, and a
// position that disappears without a close the app recorded raises "possibly liquidated".
// A failed read never counts as a closed position.
func TestWatcherGMXHealthAndPossibleLiquidation(t *testing.T) {
	e := newWatchTestEnv(t)
	pos := func(liq int64) GMXPosition {
		r, _ := gmxHealth(usd8(2000), usd8(liq), true)
		return GMXPosition{Market: "ETH", Side: "Long", SizeUSD: "10.00", MarkPrice: "2,000.00", LiquidationPrice: gmxUSDText(usd8(liq), 8),
			long: true, health: r, Health: r.Level, key: "ETH/0xC/long", marketAddr: core.Address{1}}
	}
	e.gmx = []GMXPosition{pos(1000)}
	e.pass(t)
	if got := alertsOfKind(e.open(t), "gmx_liquidation_risk"); len(got) != 0 {
		t.Fatalf("a safe position alerted: %+v", got)
	}
	e.gmx = []GMXPosition{pos(1820)} // under 10%
	e.pass(t)
	e.pass(t)
	risk := alertsOfKind(e.open(t), "gmx_liquidation_risk")
	if len(risk) != 1 || risk[0].Severity != "warning" || !strings.Contains(risk[0].Message, "WARNING") {
		t.Fatalf("warning alerts = %+v", risk)
	}
	e.gmx = []GMXPosition{pos(1920)} // under 5%
	e.pass(t)
	if risk = alertsOfKind(e.open(t), "gmx_liquidation_risk"); len(risk) != 2 || risk[0].Severity != "critical" {
		t.Fatalf("critical alerts = %+v", risk)
	}

	e.gmxErr = errors.New("read failed")
	e.pass(t)
	if gone := alertsOfKind(e.open(t), "gmx_position_gone"); len(gone) != 0 {
		t.Fatalf("a failed read counted as closed: %+v", gone)
	}
	e.gmxErr, e.gmx = nil, nil
	e.pass(t)
	gone := alertsOfKind(e.open(t), "gmx_position_gone")
	if len(gone) != 1 || gone[0].Severity != "critical" || !strings.Contains(gone[0].Message, "possibly liquidated") {
		t.Fatalf("gone alerts = %+v", gone)
	}
}

func TestEvaluateGMXHealthKnowsAppCloses(t *testing.T) {
	market := core.Address{1}
	state := map[string]string{"gmx/ETH/0xC/long": watchLevel{Level: "ok", Closed: 1, Market: "ETH", Side: "Long", MarketAddr: market.Checksum()}.encode()}
	orders := []store.GMXOrder{
		{Kind: "decrease", Status: "executed", IsLong: true, Market: market.Checksum()},
		{Kind: "stop_loss", Status: "executed", IsLong: true, Market: market.Checksum()},
	}
	out := evaluateGMXHealth(nil, state, orders, 100)
	if len(out) != 1 || !out[0].Delete || out[0].Kind != "" {
		t.Fatalf("an app close alerted: %+v", out)
	}
	out = evaluateGMXHealth(nil, state, orders[:1], 100)
	if len(out) != 1 || out[0].Kind != "gmx_position_gone" {
		t.Fatalf("an unexplained close did not alert: %+v", out)
	}
}

func TestEvaluateLPRange(t *testing.T) {
	positions := []LPPositionView{
		{TokenID: "7", Fee: 3000, TickLower: -600, TickUpper: 600, Liquidity: "100"},
		{TokenID: "8", Fee: 3000, TickLower: 1200, TickUpper: 1800, Liquidity: "100"},
		{TokenID: "9", Fee: 3000, TickLower: 1200, TickUpper: 1800, Liquidity: "0"},
	}
	out := evaluateLPRange(positions, map[uint32]int32{3000: 0}, map[string]string{"lp/5": `{"level":"in"}`})
	byKey := map[string]lpRangeResult{}
	for _, r := range out {
		byKey[r.Key] = r
	}
	if byKey["lp/7"].AlertID != "" || byKey["lp/8"].AlertID == "" || !strings.Contains(byKey["lp/8"].Message, "below its range") ||
		!byKey["lp/5"].Delete || byKey["lp/9"].Key != "" {
		t.Fatalf("results = %+v", out)
	}
	// Still out: no second alert. Back in: the next exit alerts with a new episode.
	state := map[string]string{"lp/8": byKey["lp/8"].Value}
	if again := evaluateLPRange(positions[1:2], map[uint32]int32{3000: 0}, state); len(again) != 0 {
		t.Fatalf("still out alerted again: %+v", again)
	}
	back := evaluateLPRange(positions[1:2], map[uint32]int32{3000: 1500}, state)
	if len(back) != 1 || back[0].AlertID != "" || !strings.Contains(back[0].Value, `"episode":1`) {
		t.Fatalf("back in range = %+v", back)
	}
}

func TestAaveHealthLevel(t *testing.T) {
	hf := func(milli int64) *big.Int { return new(big.Int).Mul(big.NewInt(milli), big.NewInt(1e15)) }
	for _, c := range []struct {
		prev  string
		milli int64
		want  string
	}{
		{"", 2000, gmxHealthOK},
		{"", 1150, gmxHealthWarning},
		{"", 1040, gmxHealthCritical},
		{"", 990, gmxHealthLiquidatable},
		{gmxHealthWarning, 1250, gmxHealthWarning}, // needs 1.3 to clear
		{gmxHealthWarning, 1310, gmxHealthOK},
		{gmxHealthCritical, 1100, gmxHealthCritical}, // needs 1.15 to leave critical
		{gmxHealthCritical, 1200, gmxHealthWarning},
	} {
		if got := aaveHealthLevel(c.prev, hf(c.milli)); got != c.want {
			t.Errorf("from %q at %d: %s, want %s", c.prev, c.milli, got, c.want)
		}
	}
}

// A deployed flash receiver whose code differs from the one the app deploys holds flash
// arbitrage at once, with no first-pass grace.
func TestWatcherFlagsATamperedFlashReceiver(t *testing.T) {
	e := newWatchTestEnv(t)
	receiver, _ := flash.Create2Address(e.owner, flash.CreationCode())
	delete(e.sepolia.noCode, receiver.LowerHex())
	e.pass(t)
	got := alertsOfKind(e.open(t), "flash_receiver_mismatch")
	if len(got) != 1 || got[0].HoldVenue != venueFlash || got[0].Severity != "critical" {
		t.Fatalf("receiver alerts = %+v", got)
	}
	if err := e.h.api.checkVenueHold(context.Background(), venueFlash); !isAPIError(err, "venue_changed") {
		t.Fatalf("flash not held: %v", err)
	}
}

// headServer is a loopback WebSocket that answers eth_subscribe and then sends a newHeads
// notification every 20 ms until the client leaves.
func headServer(t *testing.T, stop <-chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		_ = brw.Flush()
		frame := func(s string) []byte { return append([]byte{0x81, byte(len(s))}, s...) }
		if _, err := conn.Write(frame(`{"jsonrpc":"2.0","id":1,"result":"0xs"}`)); err != nil {
			return
		}
		for i := 0; i < 500; i++ {
			select {
			case <-stop: // the server goes away: the client must fall back to polling
				return
			default:
			}
			if _, err := conn.Write(frame(`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0xs","result":{}}}`)); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// With a WebSocket, new blocks wake passes and the status reports websocket mode; when the
// socket is gone the chain falls back to polling. Alerts still come only from passes.
func TestWatcherUsesTheWebSocketAndFallsBackToPolling(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	stopHeads := make(chan struct{})
	srv := headServer(t, stopHeads)
	var dialMu sync.Mutex
	offline := false
	e.h.api.watchSocketDial = func(context.Context) (*egress.RPCEndpoint, string, error) {
		dialMu.Lock()
		defer dialMu.Unlock()
		if offline {
			return nil, "", errors.New("no websocket")
		}
		ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: e.h.api.journal})
		return ep, "profile-1", err
	}
	StartContractWatcher(e.h.api)
	defer stopContractWatcher(e.h.api)

	waitMode := func(want string) WatchChainStatus {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			e.h.advance(time.Minute) // make Sepolia due on the next wake-up
			st, err := e.h.api.GetWatchStatus(ctx, struct{}{})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range st.Chains {
				if c.ChainID == uint64(core.Sepolia) && c.Mode == want {
					return c
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		e.h.api.watchRT.mu.Lock()
		sock := e.h.api.watchRT.socket
		stat := e.h.api.watchRT.status
		e.h.api.watchRT.mu.Unlock()
		t.Fatalf("Sepolia never reached mode %q; socket %+v status %+v", want, sock, stat)
		return WatchChainStatus{}
	}
	st := waitMode("websocket")
	if st.IntervalSec != int(watchSocketGap/time.Second) || st.State == "degraded" {
		t.Fatalf("websocket status = %+v", st)
	}
	// Passes keep running on wake-ups: the head is read again and again.
	calls := func() int { e.sepolia.mu.Lock(); defer e.sepolia.mu.Unlock(); return e.sepolia.calls_n }
	before := calls()
	time.Sleep(300 * time.Millisecond)
	e.h.advance(time.Minute)
	time.Sleep(300 * time.Millisecond)
	if calls() == before {
		t.Fatal("new heads did not wake any pass")
	}

	dialMu.Lock()
	offline = true
	dialMu.Unlock()
	close(stopHeads)
	st = waitMode("polling")
	if !strings.Contains(st.Socket, "polling instead") {
		t.Fatalf("polling status = %+v", st)
	}
}

// When a GMX position disappears without an app close, the watcher reads GMX's event log:
// a real PositionDecrease of order type 4 becomes "closed outside Access Layer", and the
// same log with order type 7 (Liquidation) becomes a confirmed liquidation.
func TestWatcherConfirmsHowAGMXPositionClosed(t *testing.T) {
	fixture := loadGMXDecreaseFixture(t)
	closeLog := fixture[len(fixture)-1] // the long's final decrease: size after 0, order type 4
	block, _ := strconv.ParseUint(strings.TrimPrefix(closeLog.BlockNumber, "0x"), 16, 64)
	withOrderType := func(data string, orderType byte) string {
		key := append(make([]byte, 31), 9)
		key = append(key, []byte("orderType")...)
		raw, _ := hex.DecodeString(strings.TrimPrefix(data, "0x"))
		at := bytes.Index(raw, key)
		if at < 32 {
			t.Fatal("orderType item not found")
		}
		out := append([]byte{}, raw...)
		out[at-1] = orderType
		return "0x" + hex.EncodeToString(out)
	}
	for _, tc := range []struct {
		name, kind, words string
		data              string
	}{
		{"closed outside", "gmx_closed_outside", "closed outside Access Layer", closeLog.Data},
		{"liquidated", "gmx_liquidated", "was liquidated", withOrderType(closeLog.Data, 7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWatchTestEnv(t)
			owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
			chain := uint64(core.Sepolia)
			if err := e.h.store.SetWalletState(context.Background(), store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
			e.owner = owner
			r, _ := gmxHealth(usd8(2000), usd8(1000), true)
			e.gmx = []GMXPosition{{Market: "ETH", Side: "Long", SizeUSD: "10.00", MarkPrice: "2,000.00", LiquidationPrice: "1,000.00",
				long: true, health: r, Health: r.Level, key: "ETH/" + gmx.WETH.Checksum() + "/long", marketAddr: gmx.ETHMarket}}
			e.arbitrum.head = block - 100 // the position is seen before its close
			e.pass(t)
			e.arbitrum.logs = []watch.Log{{Address: closeLog.Address, Topics: closeLog.Topics, Data: tc.data, BlockNumber: closeLog.BlockNumber,
				BlockHash: fmt.Sprintf("0x%064x", block), TxHash: closeLog.TxHash, LogIndex: "0x0"}}
			e.arbitrum.head = block + 100
			e.gmx = nil
			e.pass(t)
			got := alertsOfKind(e.open(t), tc.kind)
			if len(got) != 1 || !strings.Contains(got[0].Message, tc.words) || !strings.Contains(got[0].Message, closeLog.TxHash) {
				t.Fatalf("alerts = %+v", e.open(t))
			}
			if gone := alertsOfKind(e.open(t), "gmx_position_gone"); len(gone) != 0 {
				t.Fatalf("an explained close still said possibly liquidated: %+v", gone)
			}
		})
	}
}

func TestWSURLCandidatesCoverCommonProviders(t *testing.T) {
	for raw, want := range map[string][]string{
		"https://ethereum-sepolia-rpc.publicnode.com": {"https://ethereum-sepolia-rpc.publicnode.com", "https://ethereum-sepolia-rpc.publicnode.com/ws"},
		"https://sepolia.infura.io/v3/KEY":            {"https://sepolia.infura.io/v3/KEY", "https://sepolia.infura.io/ws/v3/KEY", "https://sepolia.infura.io/v3/KEY/ws"},
		"https://rpc.ankr.com/eth_sepolia/":           {"https://rpc.ankr.com/eth_sepolia/", "https://rpc.ankr.com/eth_sepolia/ws"},
	} {
		got := wsURLCandidates(raw)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
		for _, u := range got {
			if !strings.HasPrefix(u, strings.SplitN(raw, "/", 4)[0]+"//"+strings.SplitN(raw, "/", 4)[2]) {
				t.Errorf("%s: candidate %s leaves the host", raw, u)
			}
		}
	}
}

// A provider that serves WebSocket only on another path is still reached: the target falls
// through to the candidate that upgrades and keeps it.
func TestWatchSocketTargetFallsThroughToTheWorkingPath(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	heads := headServer(t, stop)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no websocket", http.StatusBadRequest) }))
	defer plain.Close()
	h := newTestHarness(t)
	var target watchSocketTarget
	for _, u := range []string{plain.URL, heads.URL} {
		ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: u, Journal: h.api.journal})
		if err != nil {
			t.Fatal(err)
		}
		target.eps = append(target.eps, ep)
	}
	defer target.close()
	conn, err := target.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if target.good != 1 {
		t.Fatalf("kept candidate %d, want 1", target.good)
	}
}

// Approvals the app makes for Morpho, to Morpho Blue, a pinned vault, or the user's own
// vault, are not unknown spenders (alerts 73 and 80 on Sepolia were this false alarm).
func TestWatcherKnowsMorphoSpenders(t *testing.T) {
	e := newWatchTestEnv(t)
	own := core.Address{19: 0x77}
	if err := e.h.store.AddMorphoVault(context.Background(), store.MorphoVault{Address: own.Checksum(), Owner: e.owner.Checksum(), Key: "my-test", Name: "Test", Symbol: "mvUSDC",
		Asset: morpho.USDC.Checksum(), Operation: "op", CreatedMs: 1}); err != nil {
		t.Fatal(err)
	}
	optimex, _ := morpho.VaultByKey("optimex-usdc")
	logAt := func(spender core.Address, block uint64) watch.Log {
		return watch.Log{Address: morpho.USDC.LowerHex(), Topics: []string{watch.ApprovalTopic, watch.AddressTopic(e.owner), watch.AddressTopic(spender)},
			Data: fmt.Sprintf("0x%064x", 2_000_000), BlockNumber: "0x" + strconv.FormatUint(block, 16), BlockHash: fmt.Sprintf("0x%064x", block),
			TxHash: fmt.Sprintf("0x%064x", block+1), LogIndex: "0x1"}
	}
	e.sepolia.logs = []watch.Log{logAt(optimex.Address, 15_000), logAt(morpho.Blue, 15_001), logAt(own, 15_002)}
	e.pass(t)
	if got := alertsOfKind(e.open(t), "approval_unknown_spender"); len(got) != 0 {
		t.Fatalf("Morpho approvals raised %d unknown-spender alerts: %+v", len(got), got)
	}
}
