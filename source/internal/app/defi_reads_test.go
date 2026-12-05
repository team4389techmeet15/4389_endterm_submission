package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"

	"github.com/ethereum/go-ethereum/crypto"
)

// defiScopes returns a local_standard and a hosted_strict tool scope of one new
// conversation each, with the privacy layer that gives handles and owner refs.
func defiScopes(t *testing.T, h *testHarness) (local, hosted *toolScope) {
	t.Helper()
	scope := func(mode thread.PrivacyMode) *toolScope {
		coord, text, err := h.api.screenUserTurn(context.Background(), newConversation(t, h), 1, "Show my DeFi records", nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return &toolScope{api: h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), screened: text, seq: 1}
	}
	return scope(thread.ModeLocalStandard), scope(thread.ModeHostedStrict)
}

// logDefiRead logs what a local model reads of one defi_read, for the live and fork tests.
func logDefiRead(t *testing.T, api *API, what string) {
	t.Helper()
	t.Log(defiReadResult(t, &toolScope{api: api, out: newResultBuilder(thread.ModeLocalStandard, nil, 1)}, what))
}

// amountHandle is an [AMT_N] handle in a result.
var amountHandle = regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)

// checkMasked fails when hosted shows any exact string or no handle, or local misses one.
func checkMasked(t *testing.T, what, local, hosted string, exact ...string) {
	t.Helper()
	for _, want := range exact {
		if !strings.Contains(local, want) {
			t.Errorf("%s local result is missing %q:\n%s", what, want, local)
		}
		if strings.Contains(hosted, want) {
			t.Errorf("%s hosted result leaks %q:\n%s", what, want, hosted)
		}
	}
	if !amountHandle.MatchString(hosted) {
		t.Errorf("%s hosted result has no amount handle:\n%s", what, hosted)
	}
}

// lpChain serves one V3 position of the wallet: token 77 in the 0.05% WETH/USDC pool with no
// liquidity and owed fees of 1.5 USDC and 0.25 WETH. Other calls go to defiChain.
type lpChain struct {
	defiChain
	manager core.Address
	pool    registry.V3Pool
}

func (c lpChain) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if method == "eth_call" && len(args) > 0 {
		raw, _ := json.Marshal(args[0])
		var call struct{ To, Data string }
		_ = json.Unmarshal(raw, &call)
		sel := func(sig string) string { return "0x" + hex.EncodeToString(crypto.Keccak256([]byte(sig))[:4]) }
		words := func(ws ...*big.Int) (json.RawMessage, error) {
			out := "0x"
			for _, w := range ws {
				out += hexWord(w)
			}
			return json.Marshal(out)
		}
		to, _ := core.ParseAddress(call.To)
		switch {
		case to == c.manager && strings.HasPrefix(call.Data, sel("balanceOf(address)")):
			return words(big.NewInt(1))
		case to == c.manager && strings.HasPrefix(call.Data, sel("tokenOfOwnerByIndex(address,uint256)")):
			return words(big.NewInt(77))
		case to == c.manager && strings.HasPrefix(call.Data, sel("positions(uint256)")):
			z := new(big.Int)
			return words(z, z, new(big.Int).SetBytes(c.pool.Token0[:]), new(big.Int).SetBytes(c.pool.Token1[:]), big.NewInt(int64(c.pool.Fee)),
				big.NewInt(60), big.NewInt(120), z, z, z, big.NewInt(1_500_000), big.NewInt(250_000_000_000_000_000))
		case to == c.pool.Address && strings.HasPrefix(call.Data, sel("slot0()")):
			z := new(big.Int)
			return words(new(big.Int).Lsh(big.NewInt(1), 96), z, z, big.NewInt(1), big.NewInt(1), z, big.NewInt(1))
		}
	}
	return c.defiChain.Call(ctx, method, args...)
}

// The liquidity reads give each position only as a P ref and each amount through the result
// builder: a hosted model reads handles, a local one the exact fees.
func TestLiquidityReadsMaskAmountsAndNameThePositionByRef(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
	reg, _ := registry.Load(core.Sepolia)
	v, ok := reg.V3TradeVenue()
	if !ok {
		t.Fatal("the Sepolia registry has no V3 venue")
	}
	pool, err := lpPool(v, 500)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(lpChain{defiChain: defiChain{reg: reg, chainHex: core.Sepolia.Hex()}, manager: v.PositionManager, pool: pool}, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	protocols, _ := registry.LoadProtocols(core.Sepolia)
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore, Protocols: protocols}, func() {}, nil
	}
	owner, err := (&toolScope{api: h.api}).walletOwner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.BeginLP(context.Background(), store.LPAction{Operation: "op-lp", Owner: owner, TokenID: "77", Kind: "collect", Status: "confirmed"}); err != nil {
		t.Fatal(err)
	}
	local, hosted := defiScopes(t, h)
	l, ho := defiReadResult(t, local, "liquidity_positions"), defiReadResult(t, hosted, "liquidity_positions")
	checkMasked(t, "liquidity_positions", l, ho, "1.5 USDC", "0.25 WETH")
	for _, got := range []string{l, ho, defiReadResult(t, hosted, "liquidity_history")} {
		if !strings.Contains(got, `"position":"P1"`) || strings.Contains(got, "77") {
			t.Errorf("the position is not named by its ref:\n%s", got)
		}
	}
}

// A bridge transfer reaches a hosted model with its amount behind a handle and its status as
// a code.
func TestBridgeHistoryMasksTheAmount(t *testing.T) {
	e := newWatchTestEnv(t)
	if err := e.h.store.BeginBridge(context.Background(), e.owner.Checksum(), store.BridgeTransfer{Operation: "op-bridge", Amount: "250000000000000000",
		Asset: "ETH", Status: "in_flight", DestChain: xchain.BaseSepolia}); err != nil {
		t.Fatal(err)
	}
	local, hosted := defiScopes(t, e.h)
	l, ho := defiReadResult(t, local, "bridge_history"), defiReadResult(t, hosted, "bridge_history")
	checkMasked(t, "bridge_history", l, ho, "0.25 ETH")
	if !strings.Contains(ho, `"status":"in_flight"`) || !strings.Contains(ho, `"destination":"Base Sepolia"`) {
		t.Errorf("hosted bridge result:\n%s", ho)
	}
}

// gmxTestPosition is a long ETH position of 13.15 USD on 0.004 ETH, marked at 1,646.87 USD,
// with its liquidation estimate at 1,580.00 USD.
func gmxTestPosition() GMXPosition {
	mark, liq := big.NewInt(164_687_000_000), big.NewInt(158_000_000_000)
	r, _ := gmxHealth(mark, liq, true)
	size, _ := new(big.Int).SetString("13150000000000000000000000000000", 10)
	return GMXPosition{Market: "ETH", Side: "Long", SizeUSD: "13.15", Collateral: "0.004", CollateralAsset: "ETH", EntryPrice: "1643.74",
		MarkPrice: "1646.87", PnL: "+0.02", LiquidationPrice: "1,580.00", Leverage: "1.99", Health: r.Level, DistancePct: gmxPercentText(r.DistanceBps),
		sizeUSD: size, nativeCollateral: true, long: true, health: r, key: "ETH/0xWETH/long"}
}

// The GMX reads give a hosted model the size, collateral and order amounts as handles, and
// leave out the entry and liquidation prices, the P&L, the leverage and the distance. The
// mark price is a market price and stays. Each position is a P ref.
func TestGMXReadsMaskAmountsAndPrivatePrices(t *testing.T) {
	e := newWatchTestEnv(t)
	e.gmx = []GMXPosition{gmxTestPosition()}
	if err := e.h.store.BeginGMX(context.Background(), e.owner.Checksum(), store.GMXOrder{
		Operation: "op-gmx", Market: "0xb6fC4C9eB02C35A134044526C62bb15014Ac0Bcc", Kind: "increase", IsLong: true,
		CollateralWei: "5000000000000000", SizeUSD: "16653925664500000000000000000000", AcceptablePrice: "1682046492114500", Status: "executed",
	}); err != nil {
		t.Fatal(err)
	}
	local, hosted := defiScopes(t, e.h)
	l, ho := defiReadResult(t, local, "gmx_orders"), defiReadResult(t, hosted, "gmx_orders")
	checkMasked(t, "gmx_orders", l, ho, "16.65 USD", "0.005 ETH", "1,682.05")
	if !strings.Contains(ho, `"status":"executed"`) || !strings.Contains(ho, `"side":"long"`) {
		t.Errorf("hosted GMX orders:\n%s", ho)
	}
	for _, what := range []string{"gmx_positions", "gmx_health"} {
		l, ho := defiReadResult(t, local, what), defiReadResult(t, hosted, what)
		checkMasked(t, what, l, ho, "13.15 USD", "0.004 ETH", "1643.74", "1,580.00", "+0.02", "1.99", gmxPercentText(gmxTestPosition().health.DistanceBps))
		for _, want := range []string{`"position":"P1"`, `"mark_price_usd":"1646.87"`, `"health":"critical"`} {
			if !strings.Contains(ho, want) {
				t.Errorf("%s hosted result is missing %s:\n%s", what, want, ho)
			}
		}
	}
}

// A sentence is a string of five or more words, or one that ends in a full stop after a space.
var goSentence = regexp.MustCompile(`^\S+(\s+\S+){4,}$|\s\S*\.$`)

// No DeFi read returns a sentence that Go wrote: every value is a code, a name, a number or a
// handle. The result builder's amount note is the one fixed text.
func TestDefiReadsReturnNoGoSentences(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	e.gmx = []GMXPosition{gmxTestPosition()}
	owner := e.owner.Checksum()
	if _, err := e.h.store.SaveWatchPass(ctx, store.WatchPass{
		Alerts: []store.WatchAlert{{DedupeKey: "k-sentence", ChainID: xchain.ArbitrumSepolia, Owner: owner, RuleID: "gmx_health", Kind: "gmx_liquidation_risk",
			Severity: "critical", Subject: "Long ETH", CreatedMs: 1, Message: "GMX Long ETH: mark 1,646.87 USD. Liquidation risk: CRITICAL (under 5%)."}},
		Activity: []store.WatchActivity{{ChainID: 11155111, Owner: owner, Block: 10, TxHash: "0x" + strings.Repeat("ab", 32), Kind: "tx_received",
			Counterparty: core.Address{19: 0xb0}.Checksum(), Decimals: 18, Amount: "1000000000000000000", OK: true, CreatedMs: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.store.AddWatchExpectation(ctx, store.WatchExpectation{ChainID: 11155111, Owner: owner, Symbol: "ETH", Amount: "1", Decimals: 18, Note: "rent", CreatedMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.BeginGMX(ctx, owner, store.GMXOrder{Operation: "op-gmx-err", Market: "0xb6fC4C9eB02C35A134044526C62bb15014Ac0Bcc", Kind: "increase",
		SizeUSD: "1", CollateralWei: "1", AcceptablePrice: "1", Status: "error"}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.SetGMXError(ctx, "op-gmx-err", "-32000", "User denied transaction signature."); err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.BeginBridge(ctx, owner, store.BridgeTransfer{Operation: "op-b", Amount: "1", Asset: "ETH", Status: "relay_failed", DestChain: xchain.OPSepolia}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.BeginLP(ctx, store.LPAction{Operation: "op-lp", Owner: owner, TokenID: "9", Kind: "mint", Status: "error", ErrorCode: "rejected", ErrorMessage: "The user declined."}); err != nil {
		t.Fatal(err)
	}
	_, hosted := defiScopes(t, e.h)
	for _, what := range []string{"watch_alerts", "watch_status", "watch_activity", "watch_expected", "gmx_orders", "gmx_positions", "gmx_health", "bridge_history", "liquidity_history"} {
		var facts any
		raw := defiReadResult(t, hosted, what)
		if err := json.Unmarshal([]byte(raw), &facts); err != nil {
			t.Fatalf("%s is not JSON: %v\n%s", what, err, raw)
		}
		var walk func(key string, v any)
		walk = func(key string, v any) {
			switch v := v.(type) {
			case map[string]any:
				for k, x := range v {
					walk(k, x)
				}
			case []any:
				for _, x := range v {
					walk(key, x)
				}
			case string:
				if key != "note" && goSentence.MatchString(v) {
					t.Errorf("%s has a sentence in %s: %q", what, key, v)
				}
			}
		}
		walk("", facts)
	}
}

// VHA-033: morphoHistoryFacts looks up token decimals by asset symbol so WETH vault
// deposits/withdrawals format with 18 decimals instead of hardcoded 6.
func TestMorphoHistoryFactsFormatsWETHVaultWith18Decimals(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	owner := e.owner.Checksum()
	if err := e.h.store.BeginMorpho(ctx, store.MorphoAction{
		Operation: "op-weth-vault-dep",
		Owner:     owner,
		Action:    "vault_deposit",
		TargetKey: "my-weth-vault",
		Target:    core.Address{19: 0x33}.Checksum(),
		Asset:     "WETH",
		Amount:    "1000000000000000000", // 1 WETH (18 decimals)
		Status:    "confirmed",
		CreatedMs: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.store.BeginMorpho(ctx, store.MorphoAction{
		Operation: "op-usdc-vault-dep",
		Owner:     owner,
		Action:    "vault_deposit",
		TargetKey: "optimex-usdc",
		Target:    core.Address{19: 0x34}.Checksum(),
		Asset:     "USDC",
		Amount:    "5000000", // 5 USDC (6 decimals)
		Status:    "confirmed",
		CreatedMs: 101,
	}); err != nil {
		t.Fatal(err)
	}
	local, _ := defiScopes(t, e.h)
	raw := defiReadResult(t, local, "morpho_history")
	var out struct {
		Actions []struct {
			Action string `json:"action"`
			Target string `json:"target"`
			Amount string `json:"amount"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("unmarshal morpho_history: %v\n%s", err, raw)
	}
	gotByTarget := map[string]string{}
	for _, a := range out.Actions {
		gotByTarget[a.Target] = a.Amount
	}
	if got := gotByTarget["my-weth-vault"]; got != "1 WETH" {
		t.Fatalf("my-weth-vault amount = %q, want %q (raw=%s)", got, "1 WETH", raw)
	}
	if got := gotByTarget["optimex-usdc"]; got != "5 USDC" {
		t.Fatalf("optimex-usdc amount = %q, want %q (raw=%s)", got, "5 USDC", raw)
	}
}
