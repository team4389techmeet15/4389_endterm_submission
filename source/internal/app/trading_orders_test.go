package app

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"
)

func tradeHarness(t *testing.T, chain core.ChainID) *testHarness {
	t.Helper()
	h := newTestHarness(t)
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceWatchOnly, Address: owner, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "rpc_test", Label: "test", ChainID: chain, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "0123456789abcdef0123456789abcdef", CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	return h
}

func limitRequest() CreateOrderRequest {
	return CreateOrderRequest{
		Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "46000", ExpiresInS: 3600,
	}
}

func TestCreateListCancelOrder(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	res, err := h.api.CreateOrder(ctx, limitRequest())
	if err != nil {
		t.Fatal(err)
	}
	o := res.Order
	if o.State != "armed" || o.AmountIn != "10000000000000000" || o.Price != "46000" || o.FillsTotal != 1 || o.DecimalsIn != 18 {
		t.Fatalf("created order = %+v", o)
	}
	if n := len(h.prompter.confirmReqs); n != 1 || !strings.Contains(h.prompter.confirmReqs[0].Message, "when ETH is at or above 46000 USDC") {
		t.Errorf("confirm dialog = %+v", h.prompter.confirmReqs)
	}
	list, err := h.api.ListOrders(ctx, ListOrdersRequest{})
	if err != nil || len(list.Orders) != 1 || list.Orders[0].ID != o.ID {
		t.Fatalf("ListOrders = %+v, %v", list, err)
	}
	c, err := h.api.CancelOrder(ctx, OrderIDRequest{ID: o.ID})
	if err != nil || c.Order.State != "cancelled" || c.Order.Reason != "user_cancelled" {
		t.Fatalf("CancelOrder = %+v, %v", c, err)
	}
	if _, err := h.api.CancelOrder(ctx, OrderIDRequest{ID: o.ID}); err == nil {
		t.Error("cancelling twice succeeded")
	}
	if _, err := h.api.CancelOrder(ctx, OrderIDRequest{ID: "ord_missing"}); err == nil {
		t.Error("cancelling a missing order succeeded")
	}
}

func TestCreateOrderRefusals(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	cases := map[string]func(r *CreateOrderRequest){
		"unknown asset":      func(r *CreateOrderRequest) { r.AssetOut = "DAI" },
		"too many decimals":  func(r *CreateOrderRequest) { r.AmountIn = "0.0000000000000000001" },
		"amount with comma":  func(r *CreateOrderRequest) { r.AmountIn = "1,5" },
		"price exponent":     func(r *CreateOrderRequest) { r.Price = "4.6e4" },
		"no expiry":          func(r *CreateOrderRequest) { r.ExpiresInS = 0 },
		"expiry over 30 d":   func(r *CreateOrderRequest) { r.ExpiresInS = 31 * 86400 },
		"wrong price pair":   func(r *CreateOrderRequest) { r.PriceQuote = "ETH" },
		"no direction":       func(r *CreateOrderRequest) { r.Op = "" },
		"stop without floor": func(r *CreateOrderRequest) { r.Kind = "stop_loss" },
		"same asset":         func(r *CreateOrderRequest) { r.AssetOut = "ETH" },
	}
	for name, mutate := range cases {
		r := limitRequest()
		mutate(&r)
		if _, err := h.api.CreateOrder(ctx, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	h.prompter.confirmAllow = false
	if _, err := h.api.CreateOrder(ctx, limitRequest()); err == nil || !strings.Contains(err.Error(), "not created") {
		t.Errorf("declined dialog: err = %v", err)
	}
	if list, _ := h.api.ListOrders(ctx, ListOrdersRequest{}); len(list.Orders) != 0 {
		t.Errorf("refused orders were stored: %+v", list.Orders)
	}
}

func TestCreateOrderNeedsVenue(t *testing.T) {
	h := tradeHarness(t, core.Anvil)
	if _, err := h.api.CreateOrder(context.Background(), limitRequest()); err == nil || !strings.Contains(err.Error(), "Sepolia only") {
		t.Fatalf("Anvil order: err = %v", err)
	}
}

func TestDCAOrderStartsDue(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	res, err := h.api.CreateOrder(context.Background(), CreateOrderRequest{
		Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.002", PriceBase: "ETH", PriceQuote: "USDC",
		PeriodS: 86400, Fills: 7, ExpiresInS: 8 * 86400,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Order.NextAtMs != h.clock().UnixMilli() || res.Order.FillsTotal != 7 || res.Order.Op != "" {
		t.Errorf("DCA order = %+v", res.Order)
	}
}

func TestDecideArmed(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	spec, err := specFromRequest(reg, limitRequest(), timeAt(1_000))
	if err != nil {
		t.Fatal(err)
	}
	o := store.TradeOrder{State: "armed", ExpiresAtMs: spec.ExpiresAtMs}
	minOut, _ := spec.MinOut(spec.Price) // 460 USDC for 0.01 ETH at 46000
	market := func(twap string, quoteOut int64) orderMarket {
		r, _ := price.ParseDecimal(twap)
		return orderMarket{Twap: r, MinOut: minOut, Quote: venue.Quote{AmountOut: big.NewInt(quoteOut)}}
	}
	cases := []struct {
		name   string
		m      orderMarket
		now    int64
		next   order.State
		reason string
	}{
		{"below limit", market("45900", 461_000_000), 2_000, order.Armed, "waiting_price"},
		{"twap reached, quote short", market("46100", 459_000_000), 2_000, order.Armed, "quote_below_worst_price"},
		{"both reached", market("46100", 461_000_000), 2_000, order.Triggered, "price_reached"},
		{"expired", market("46100", 461_000_000), spec.ExpiresAtMs, order.Expired, "expired"},
	}
	for _, c := range cases {
		d := decideArmed(spec, o, c.m, c.now)
		if d.Next != c.next || d.Reason != c.reason {
			t.Errorf("%s: %+v, want %s %s", c.name, d, c.next, c.reason)
		}
	}
	dca := spec
	dca.Kind, dca.Op, dca.Price = order.KindDCA, order.OpNone, nil
	if d := decideArmed(dca, store.TradeOrder{NextAtMs: 5_000, ExpiresAtMs: spec.ExpiresAtMs}, orderMarket{Quote: venue.Quote{AmountOut: big.NewInt(1)}}, 4_000); d.Reason != "waiting_period" {
		t.Errorf("DCA before its period: %+v", d)
	}
}

func TestDecimalToBase(t *testing.T) {
	for in, want := range map[string]string{"0.01": "10000000000000000", "1": "1000000000000000000", "100.5": "100500000000000000000"} {
		got, err := decimalToBase(in, 18)
		if err != nil || got.String() != want {
			t.Errorf("decimalToBase(%s) = %v, %v", in, got, err)
		}
	}
	if _, err := decimalToBase("0.0000001", 6); err == nil {
		t.Error("7 decimals for a 6-decimal asset accepted")
	}
	if got := ratText(big.NewRat(921, 20)); got != "46.05" {
		t.Errorf("ratText = %s", got)
	}
}

func timeAt(ms int64) time.Time { return time.UnixMilli(ms) }

func TestCreateBracketDirections(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	// Selling ETH (the price base): stop when ETH falls, take profit when it rises.
	res, err := h.api.CreateBracket(ctx, CreateBracketRequest{
		AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC",
		Stop: "44000", StopFloor: "43500", TakeProfit: "47000", ExpiresInS: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopLoss.Op != "lte" || res.TakeProfit.Op != "gte" || res.StopLoss.Floor != "43500" ||
		res.StopLoss.OCOGroup == "" || res.StopLoss.OCOGroup != res.TakeProfit.OCOGroup {
		t.Fatalf("ETH bracket = %+v / %+v", res.StopLoss, res.TakeProfit)
	}
	// Selling USDC priced in USDC per ETH: USDC loses value as ETH rises, so the stop is gte.
	res, err = h.api.CreateBracket(ctx, CreateBracketRequest{
		AssetIn: "USDC", AssetOut: "ETH", AmountIn: "10", PriceBase: "ETH", PriceQuote: "USDC",
		Stop: "47000", StopFloor: "47500", TakeProfit: "43000", ExpiresInS: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopLoss.Op != "gte" || res.TakeProfit.Op != "lte" {
		t.Fatalf("USDC bracket = %+v / %+v", res.StopLoss, res.TakeProfit)
	}
	bad := []CreateBracketRequest{
		// Take-profit worse than the stop.
		{AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC", Stop: "44000", StopFloor: "43500", TakeProfit: "43000", ExpiresInS: 3600},
		// Floor better than the stop.
		{AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC", Stop: "44000", StopFloor: "44500", TakeProfit: "47000", ExpiresInS: 3600},
		// No floor.
		{AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC", Stop: "44000", TakeProfit: "47000", ExpiresInS: 3600},
	}
	for i, r := range bad {
		if _, err := h.api.CreateBracket(ctx, r); err == nil {
			t.Errorf("bad bracket %d accepted", i)
		}
	}
	if list, _ := h.api.ListOrders(ctx, ListOrdersRequest{}); len(list.Orders) != 4 {
		t.Errorf("orders stored = %d, want 4", len(list.Orders))
	}
}

func TestCreateOrderAndBracketRequirePrompter(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	h.api.prompter = nil
	ctx := context.Background()

	if _, err := h.api.CreateOrder(ctx, limitRequest()); err == nil {
		t.Fatal("CreateOrder with nil prompter succeeded, want fail-closed error")
	}
	if _, err := h.api.CreateBracket(ctx, CreateBracketRequest{
		AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC",
		Stop: "44000", StopFloor: "43500", TakeProfit: "47000", ExpiresInS: 3600,
	}); err == nil {
		t.Fatal("CreateBracket with nil prompter succeeded, want fail-closed error")
	}
	if list, err := h.api.ListOrders(ctx, ListOrdersRequest{}); err != nil || len(list.Orders) != 0 {
		t.Fatalf("orders stored after nil-prompter refusals = %+v, %v", list.Orders, err)
	}
}

func TestAfterFillDCALifecycle(t *testing.T) {
	const day = int64(86400)
	start := int64(1_000_000_000)
	o := store.TradeOrder{Kind: "dca", PeriodS: day, FillsTotal: 3, NextAtMs: start, PendingOp: "op", PendingTx: [32]byte{1}}

	next, to := afterFill(o, order.KindDCA, start+60_000)
	if to != order.Armed || next.FillsDone != 1 || next.NextAtMs != start+day*1000 || next.PendingOp != "" || next.PendingTx != ([32]byte{}) {
		t.Fatalf("first fill: %s %+v", to, next)
	}
	// The app was closed for two days: the next fill waits for the next period, no catch-up.
	next, to = afterFill(next, order.KindDCA, start+3*day*1000+5_000)
	if to != order.Armed || next.FillsDone != 2 || next.NextAtMs != start+4*day*1000 {
		t.Fatalf("after a gap: %s %+v", to, next)
	}
	next, to = afterFill(next, order.KindDCA, start+4*day*1000+1_000)
	if to != order.Filled || next.FillsDone != 3 {
		t.Fatalf("last fill: %s %+v", to, next)
	}
	if _, to := afterFill(store.TradeOrder{FillsTotal: 1}, order.KindLimit, 1); to != order.Filled {
		t.Errorf("limit after fill = %s", to)
	}
}

func TestEngineRearmsUnansweredFill(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	res, err := h.api.CreateOrder(ctx, limitRequest())
	if err != nil {
		t.Fatal(err)
	}
	o, _ := h.store.GetTradeOrder(ctx, res.Order.ID)
	o, _ = h.api.moveOrder(ctx, o, order.Triggered, "price_reached")
	o, _ = h.api.moveOrder(ctx, o, order.Filling, "awaiting_wallet")
	// A second order whose wallet answered with a hash must never be re-armed by time.
	res2, _ := h.api.CreateOrder(ctx, limitRequest())
	o2, _ := h.store.GetTradeOrder(ctx, res2.Order.ID)
	o2, _ = h.api.moveOrder(ctx, o2, order.Triggered, "price_reached")
	o2, _ = h.api.moveOrder(ctx, o2, order.Filling, "awaiting_wallet")
	next := o2
	next.PendingTx = [32]byte{9}
	if _, err := h.store.UpdateTradeOrder(ctx, next, o2.Revision); err != nil {
		t.Fatal(err)
	}

	h.nowMu.Lock()
	h.now = h.now.Add(11 * time.Minute)
	h.nowMu.Unlock()
	// No chain is configured for this harness, so only the time rules run; tracking errors are ignored.
	_ = h.api.runTradeEngineOnce(ctx)

	got, _ := h.store.GetTradeOrder(ctx, o.ID)
	if got.State != "failed" || got.Reason != "wallet_no_answer" {
		t.Errorf("unanswered fill: %s %s", got.State, got.Reason)
	}
	got2, _ := h.store.GetTradeOrder(ctx, o2.ID)
	if got2.State != "filling" || got2.PendingTx != ([32]byte{9}) {
		t.Errorf("fill with a hash was re-armed: %s %s", got2.State, got2.Reason)
	}
}
