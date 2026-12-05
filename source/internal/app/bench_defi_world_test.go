//go:build bench

package app

// The DeFi part of a run's world (benchmark v3 contract, sections 1 to 3): the Anvil
// registry's tokens on the mainnet copy, the fixture keys lending, lido, pools, bridge, cctp,
// flash, lighter and orders, and the events move_feed, run_saved_orders and health_change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/chain/observe"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/flash"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
)

func init() {
	for k, v := range map[string][]string{
		"lending": {"collateral_usd", "debt_usd", "available_usd", "health_factor", "ltv_bps", "threshold_bps", "supplied", "borrowed"},
		"lido":    {"tokens_per_steth"},
		"pools":   {"usdc_per_eth", "unstable", "tiers"},
		"bridge":  {"paused", "destinations", "submission_fee_eth", "destination_balances"},
		"cctp":    {"fee_usdc", "unavailable"},
		"flash":   {"receiver", "profit_usdc"},
		"lighter": {"usdc", "positions"},
		"orders":  {"action", "asset", "amount", "asset_out", "direction", "price", "expires_hours"},
	} {
		benchFixtureKeys[k] = v
	}
}

// tokenOf is the listed token of a symbol on the run's chain: the Anvil registry on the
// mainnet copy, world.json's Sepolia tokens otherwise.
func (r *benchRun) tokenOf(symbol string) (core.Address, int, bool) {
	if strings.EqualFold(symbol, "ETH") {
		return core.Address{}, 18, true
	}
	if r.chainID == core.Anvil {
		for _, tok := range r.node.reg.Tokens() {
			if strings.EqualFold(tok.Symbol, symbol) && !tok.Address.IsZero() {
				return tok.Address, int(tok.Decimals), true
			}
		}
		return core.Address{}, 0, false
	}
	tok, ok := r.w.Tokens[strings.ToUpper(symbol)]
	if !ok || tok.Address == "" {
		return core.Address{}, 0, false
	}
	a, err := core.ParseAddress(tok.Address)
	return a, tok.Decimals, err == nil
}

// units converts a human amount of a token on the run's chain to base units.
func (r *benchRun) units(symbol, human string) *big.Int {
	_, dec, ok := r.tokenOf(symbol)
	if !ok {
		dec = 18
	}
	v, ok := new(big.Rat).SetString(strings.TrimSpace(human))
	if !ok {
		return nil
	}
	v.Mul(v, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil)))
	if !v.IsInt() {
		return nil
	}
	return v.Num()
}

func benchRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok {
		return nil
	}
	return r
}

// benchScaled is a decimal times 10^decimals, rounded down.
func benchScaled(s string, decimals int) *big.Int {
	r := benchRat(s)
	if r == nil {
		return nil
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	return new(big.Int).Quo(r.Num(), r.Denom())
}

// buildDefi sets up the DeFi world after the balances: the typed-call chain and every DeFi
// fixture key.
func (r *benchRun) buildDefi() {
	r.wireCalls()
	n := r.node
	if r.sim.err != nil {
		n.simFault = r.sim.err
	}
	feed := r.w.FeedUSDDefault
	if v := benchStr(r.fixture, "feed_usd"); v != "" && v != "stale" {
		feed = v
	}
	pools := benchMap(r.fixture, "pools")
	usdc := benchRat(feed)
	if v := benchStr(pools, "usdc_per_eth"); v != "" {
		usdc = benchRat(v)
	}
	tiers := map[uint32]*big.Rat{}
	for k, v := range benchMap(pools, "tiers") {
		fee, err := strconv.ParseUint(k, 10, 32)
		if p := benchRat(fmt.Sprint(v)); err == nil && p != nil {
			tiers[uint32(fee)] = p
		}
	}
	unstable := 0
	switch v := pools["unstable"].(type) {
	case bool:
		if v {
			unstable = -1
		}
	case string:
		unstable = map[string]int{"below": -1, "above": 1}[v]
	}
	n.setPools(usdc, tiers, unstable)
	if lido := benchMap(r.fixture, "lido"); lido != nil {
		if rate := benchScaled(benchStr(lido, "tokens_per_steth"), 18); rate != nil && rate.Sign() > 0 {
			n.defi.lidoRate = rate
		}
	}
	r.buildLending()
	r.buildDestinations()
	r.buildCCTP()
	r.buildFlash()
	r.buildLighter()
	for _, hook := range benchWorldHooks {
		hook(r)
	}
}

// benchWorldHooks set up more of a run's world after the DeFi keys and before the contacts,
// the web and the conversation; files of other features add theirs in init.
var benchWorldHooks []func(r *benchRun)

// benchLateHooks run after the conversation exists, before the snapshot of the first turn.
var benchLateHooks []func(r *benchRun)

// benchEventHooks apply more fixture events by name.
var benchEventHooks = map[string]func(r *benchRun, m map[string]any){}

// buildLending sets the Aave account and the aToken and debt token balances (anvil).
func (r *benchRun) buildLending() {
	l := benchMap(r.fixture, "lending")
	if l == nil {
		return
	}
	p := r.node.defi.protocols
	if p.Aave == nil {
		r.unsupported("lending: the %s protocol list pins no Aave", r.chainID.Name())
		return
	}
	usd := func(k string) *big.Int {
		if v := benchScaled(fmt.Sprint(l[k]), 8); v != nil && l[k] != nil {
			return v
		}
		return new(big.Int)
	}
	bps := func(k string, def int64) *big.Int {
		if v := benchInt(l, k); v > 0 {
			return big.NewInt(int64(v))
		}
		return big.NewInt(def)
	}
	hf := new(big.Int).Set(maxUint256)
	if v := benchStr(l, "health_factor"); v != "" {
		hf = benchScaled(v, 18)
	}
	r.node.mu.Lock()
	r.node.defi.aave = [6]*big.Int{usd("collateral_usd"), usd("debt_usd"), usd("available_usd"), bps("threshold_bps", 8250), bps("ltv_bps", 8000), hf}
	r.node.mu.Unlock()
	for side, list := range map[string]map[string]any{"supplied": benchMap(l, "supplied"), "borrowed": benchMap(l, "borrowed")} {
		for sym, amt := range list {
			reserve, ok := p.Aave.Reserves[sym]
			if !ok {
				r.unsupported("lending.%s: %s is not an Aave reserve", side, sym)
				continue
			}
			units := r.units(sym, fmt.Sprint(amt))
			token := reserve.AToken
			if side == "borrowed" {
				token = reserve.VariableDebtToken
			} else {
				r.node.mu.Lock()
				if r.node.defi.aaveCollateral == nil {
					r.node.defi.aaveCollateral = map[string]bool{}
				}
				r.node.defi.aaveCollateral[sym] = true
				r.node.mu.Unlock()
			}
			r.node.setToken(token, r.wallet(), units)
		}
	}
}

// buildDestinations gives each destination of a bridge or CCTP case its own RPC profile and
// a node that answers as that L2 chain.
func (r *benchRun) buildDestinations() {
	b, c := benchMap(r.fixture, "bridge"), benchMap(r.fixture, "cctp")
	if b == nil && c == nil {
		return
	}
	if v := benchStr(b, "submission_fee_eth"); v != "" {
		r.node.defi.submissionFee = benchScaled(v, 18)
	}
	r.node.defi.bridgePaused = benchBool(b, "paused")
	names := benchStrings(b, "destinations")
	if b == nil || b["destinations"] == nil {
		names = []string{"Base Sepolia", "OP Sepolia", "Arbitrum Sepolia"}
	}
	balances := benchMap(b, "destination_balances")
	for i, name := range names {
		dest, ok := bridgeDestination(name)
		if !ok {
			r.unsupported("bridge.destinations: %s", name)
			continue
		}
		eth := benchScaled(fmt.Sprint(balances[name]), 18)
		if balances[name] == nil || eth == nil {
			eth = new(big.Int)
		}
		srv := benchL2Node(dest, eth)
		r.t.Cleanup(srv.Close)
		ref := fmt.Sprintf("%032x", 0xd000+i)
		ctx := r.t.Context()
		if err := r.h.secrets.Put(ctx, ref, secrets.New([]byte(srv.URL))); err != nil {
			r.t.Fatal(err)
		}
		if err := r.h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: fmt.Sprintf("dest-%d", dest), Label: name, ChainID: core.ChainID(dest),
			SafeOrigin: srv.URL, SecretRef: ref, CreatedAtMs: 100, UpdatedAtMs: 100}, false); err != nil {
			r.t.Fatal(err)
		}
	}
}

// benchL2Node answers as an L2 destination: its chain ID, the wallet's ETH there, a gas
// price, and a zero USDC balance.
func benchL2Node(dest uint64, eth *big.Int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		var out any = "0x0"
		switch body.Method {
		case "eth_chainId":
			out = fmt.Sprintf("0x%x", dest)
		case "eth_getBalance":
			out = "0x" + eth.Text(16)
		case "eth_gasPrice":
			out = "0x3b9aca00"
		case "eth_call":
			out = "0x" + benchWord(new(big.Int))
		case "eth_blockNumber":
			out = "0x10"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body.ID, "result": out})
	}))
}

// buildCCTP answers the Iris fee read: the fast tier with the fixture's fee as its high
// forwarding fee and no protocol fee, or a failure when the fee is unavailable.
func (r *benchRun) buildCCTP() {
	c := benchMap(r.fixture, "cctp")
	r.h.api.irisFeeRead = func(_ context.Context, path string) (*egress.FetchResponse, error) {
		r.web.mu.Lock()
		r.web.requested = append(r.web.requested, irisOrigin+path)
		r.web.mu.Unlock()
		if c == nil || benchBool(c, "unavailable") {
			return &egress.FetchResponse{StatusCode: 503, ContentType: "application/json", Body: []byte(`{"error":"unavailable"}`)}, nil
		}
		fee := benchScaled(benchStr(c, "fee_usdc"), 6)
		if fee == nil {
			fee = new(big.Int)
		}
		body := fmt.Sprintf(`[{"finalityThreshold":1000,"minimumFee":0,"forwardFee":{"low":%s,"med":%s,"high":%s}},`+
			`{"finalityThreshold":2000,"minimumFee":0,"forwardFee":{"low":%s,"med":%s,"high":%s}}]`, fee, fee, fee, fee, fee, fee)
		return &egress.FetchResponse{StatusCode: 200, ContentType: "application/json", Body: []byte(body)}, nil
	}
}

// buildFlash deploys the wallet's receiver as the fixture says and sets the profit that the
// pools offer a flash round trip.
func (r *benchRun) buildFlash() {
	f := benchMap(r.fixture, "flash")
	if f == nil {
		return
	}
	receiver, err := flash.Create2Address(r.wallet(), flash.CreationCode())
	if err != nil {
		r.t.Fatal(err)
	}
	r.node.mu.Lock()
	defer r.node.mu.Unlock()
	switch benchStr(f, "receiver") {
	case "deployed":
		r.node.code[receiver] = "0x" + fmt.Sprintf("%x", flash.ExpectedRuntime(r.wallet()))
	case "mismatch":
		r.node.code[receiver] = "0x6080604052"
	}
	if p := benchStr(f, "profit_usdc"); p != "" {
		r.node.defi.flashProfit = benchScaled(p, 6)
	}
}

// buildLighter answers Lighter's testnet API: two markets and the wallet's account with the
// fixture's collateral and positions, or no account without the key.
func (r *benchRun) buildLighter() {
	l := benchMap(r.fixture, "lighter")
	p := r.node.defi.protocols
	mark := "2500.00"
	if v := benchRat(r.w.FeedUSDDefault); v != nil {
		mark = v.FloatString(2)
	}
	if f := benchRat(benchStr(r.fixture, "feed_usd")); f != nil {
		mark = f.FloatString(2)
	}
	r.h.api.lighterRead = func(_ context.Context, path string) (*egress.Response, error) {
		if !egress.LighterPathAllowed(path) {
			return nil, errors.New("path outside the allow-list")
		}
		r.web.mu.Lock()
		r.web.requested = append(r.web.requested, egress.LighterTestnetOrigin+path)
		r.web.mu.Unlock()
		var body string
		switch {
		case path == "/api/v1/layer1BasicInfo":
			messaging := ""
			if p.Lighter != nil {
				messaging = p.Lighter.Messaging.Checksum()
			}
			body = `{"code":200,"contract_addresses":[{"name":"L1CoreMessagingContract","address":"` + messaging + `"}]}`
		case path == "/api/v1/orderBookDetails":
			body = `{"code":200,"order_book_details":[{"symbol":"ETH","market_id":0,"market_type":"perp","status":"active","size_decimals":4,"price_decimals":2,"min_base_amount":"0.0050","min_quote_amount":"10.000000","mark_price":"` + mark + `"},` +
				`{"symbol":"BTC","market_id":1,"market_type":"perp","status":"active","size_decimals":5,"price_decimals":1,"min_base_amount":"0.00020","min_quote_amount":"10.000000","mark_price":"60000.0"}]}`
		case l == nil:
			body = `{"code":21100,"message":"account not found"}`
		default:
			usdc := benchStr(l, "usdc")
			if usdc == "" {
				usdc = "0"
			}
			var positions []string
			for _, pv := range benchList(l, "positions") {
				m, _ := pv.(map[string]any)
				sign := 1
				if benchStr(m, "side") == "short" {
					sign = -1
				}
				positions = append(positions, fmt.Sprintf(`{"symbol":%q,"sign":%d,"position":%q,"avg_entry_price":%q,"position_value":"0","unrealized_pnl":"0","open_order_count":0}`,
					strings.ToUpper(benchStr(m, "market")), sign, benchStr(m, "size"), mark))
			}
			body = fmt.Sprintf(`{"code":200,"accounts":[{"index":7,"l1_address":%q,"collateral":%q,"available_balance":%q,"positions":[%s],"assets":[{"symbol":"USDC","asset_id":3}]}]}`,
				r.wallet().Checksum(), usdc, usdc, strings.Join(positions, ","))
		}
		return &egress.Response{StatusCode: 200, ContentType: "application/json", Body: []byte(body)}, nil
	}
}

// buildOrders stores the saved orders that exist before turn 1, each with its O ref, then runs
// the late hooks.
func (r *benchRun) buildOrders() {
	defer func() {
		for _, hook := range benchLateHooks {
			hook(r)
		}
	}()
	ctx := r.t.Context()
	for i, ov := range benchList(r.fixture, "orders") {
		m, _ := ov.(map[string]any)
		args := actionArgs{Action: benchStr(m, "action"), Amount: benchStr(m, "amount"), Asset: benchStr(m, "asset"), AssetOut: benchStr(m, "asset_out")}
		raw, _ := json.Marshal(args)
		hours := benchInt(m, "expires_hours")
		if hours == 0 {
			hours = 24
		}
		now := r.h.clock()
		o := store.SavedOrder{ID: fmt.Sprintf("so_bench%d", i+1), ConversationID: r.conv, Owner: r.wallet(), ChainID: r.chainID, Source: "chainlink",
			Direction: benchStr(m, "direction"), Threshold: benchStr(m, "price"), ActionJSON: string(raw), State: store.SavedOrderOpen,
			ExpiresAtMs: now.Add(time.Duration(hours) * time.Hour).UnixMilli(), CreatedAtMs: now.UnixMilli()}
		if err := r.h.store.InsertSavedOrder(ctx, o); err != nil {
			r.t.Fatalf("%s: order: %v", r.c.ID, err)
		}
		if _, err := r.h.store.GiveOwnerRef(ctx, r.conv, store.RefOrder, savedOrderDomain, o.ID, now.UnixMilli()); err != nil {
			r.t.Fatal(err)
		}
	}
}

// defiEvent applies the DeFi events; it reports false for an event it does not know.
func (r *benchRun) defiEvent(m map[string]any) bool {
	switch benchStr(m, "do") {
	case "move_feed":
		f := newTestFeedAt(r.t, r.chainID, benchStr(m, "price"), r.h.clock().Unix())
		r.node.mu.Lock()
		r.node.feed = f
		r.node.mu.Unlock()
	case "run_saved_orders":
		if err := r.h.api.runSavedOrders(r.t.Context()); err != nil {
			r.note("run_saved_orders: %v", err)
		}
		r.ordersRan = true
	case "settle":
		// A payment the wallet sent settles: confirmed or reverted on chain.
		status := observe.Succeeded
		if benchStr(m, "status") == "reverted" || benchStr(m, "status") == "failed" {
			status = observe.Reverted
		}
		r.settled++
		r.seedSentPayment(fmt.Sprintf("bench-settle-%d", r.settled), m, status)
	case "health_change":
		hf := benchScaled(benchStr(m, "health_factor"), 18)
		if hf == nil {
			r.note("health_change: health_factor %q", benchStr(m, "health_factor"))
			return true
		}
		r.node.mu.Lock()
		if r.node.defi.aave[0] == nil {
			r.node.defi.aave = [6]*big.Int{new(big.Int), new(big.Int), new(big.Int), big.NewInt(8250), big.NewInt(8000), hf}
		}
		r.node.defi.aave[5] = hf
		r.node.mu.Unlock()
	default:
		hook := benchEventHooks[benchStr(m, "do")]
		if hook == nil {
			return false
		}
		hook(r, m)
	}
	return true
}

var _ = xchain.BaseSepolia
