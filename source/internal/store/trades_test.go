package store

import (
	"errors"
	"testing"

	"accesslayer/internal/core"
)

func openTradeStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

var tradeOwner = core.Address{19: 0x33}

func sampleOrder() TradeOrder {
	return TradeOrder{
		ID: "ord_1", ChainID: core.Sepolia, Owner: tradeOwner, Kind: "limit",
		AssetIn: "ETH", AssetOut: "USDC", AmountIn: "10000000000000000",
		PriceBase: "ETH", PriceQuote: "USDC", PriceOp: "gte", Price: "46000",
		FillsTotal: 1, ExpiresAtMs: 2_000, Mode: "wallet", State: "armed", Revision: 1,
		CreatedAtMs: 1_000, UpdatedAtMs: 1_000,
	}
}

func TestTradeOrderLifecycle(t *testing.T) {
	s := openTradeStore(t)
	ctx := t.Context()
	o := sampleOrder()
	if err := s.CreateTradeOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTradeOrder(ctx, o.ID)
	if err != nil || got != o {
		t.Fatalf("GetTradeOrder = %+v, %v", got, err)
	}

	next := got
	next.State, next.Reason, next.UpdatedAtMs = "triggered", "price_reached", 1_500
	updated, err := s.UpdateTradeOrder(ctx, next, 1)
	if err != nil || updated.Revision != 2 || updated.State != "triggered" {
		t.Fatalf("UpdateTradeOrder = %+v, %v", updated, err)
	}
	// A second writer still holding revision 1 loses.
	if _, err := s.UpdateTradeOrder(ctx, next, 1); !errors.Is(err, ErrStaleOrder) {
		t.Errorf("stale update: err = %v, want ErrStaleOrder", err)
	}
	open, err := s.ListTradeOrders(ctx, core.Sepolia, tradeOwner, true)
	if err != nil || len(open) != 1 {
		t.Fatalf("open orders = %d, %v", len(open), err)
	}
	done := updated
	done.State, done.Reason, done.FillsDone, done.UpdatedAtMs = "filled", "", 1, 1_600
	if _, err := s.UpdateTradeOrder(ctx, done, 2); err != nil {
		t.Fatal(err)
	}
	if open, _ := s.ListTradeOrders(ctx, core.Sepolia, tradeOwner, true); len(open) != 0 {
		t.Errorf("filled order still listed as open")
	}
	events, err := s.ListTradeOrderEvents(ctx, o.ID)
	if err != nil || len(events) != 3 {
		t.Fatalf("events = %+v, %v", events, err)
	}
	if events[0].ToState != "armed" || events[1].ToState != "triggered" || events[2].FromState != "triggered" || events[2].ToState != "filled" {
		t.Errorf("events = %+v", events)
	}
}

func TestTradeOrderRejectsBadRows(t *testing.T) {
	s := openTradeStore(t)
	ctx := t.Context()
	cases := map[string]func(o *TradeOrder){
		"mainnet":          func(o *TradeOrder) { o.ChainID = core.ChainID(1) },
		"same assets":      func(o *TradeOrder) { o.AssetOut = o.AssetIn },
		"amount with dot":  func(o *TradeOrder) { o.AmountIn = "1.5" },
		"zero amount":      func(o *TradeOrder) { o.AmountIn = "0" },
		"unknown kind":     func(o *TradeOrder) { o.Kind = "margin" },
		"unknown mode":     func(o *TradeOrder) { o.Mode = "delegated" },
		"not armed":        func(o *TradeOrder) { o.State = "filled" },
		"done over total":  func(o *TradeOrder) { o.FillsDone = 2 },
		"no expiry":        func(o *TradeOrder) { o.ExpiresAtMs = 0 },
		"bad price op":     func(o *TradeOrder) { o.PriceOp = "eq" },
		"revision not one": func(o *TradeOrder) { o.Revision = 2 },
	}
	for name, mutate := range cases {
		o := sampleOrder()
		o.ID = "ord_" + name
		mutate(&o)
		if err := s.CreateTradeOrder(ctx, o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTradeFillsIdempotentAndOrdered(t *testing.T) {
	s := openTradeStore(t)
	ctx := t.Context()
	f := TradeFill{
		ID: "fill_a", ChainID: core.Sepolia, Owner: tradeOwner, TxHash: [32]byte{1}, BlockNumber: 10, Seq: 10_000_002,
		Pool: core.Address{19: 0x55}, AssetIn: "ETH", AmountIn: "10000000000000000", AssetOut: "USDC", AmountOut: "450440275",
		FeeWei: "126232", CreatedAtMs: 5,
	}
	if err := s.RecordTradeFill(ctx, f); err != nil {
		t.Fatal(err)
	}
	// The same transaction again, even under another id and time, is a no-op.
	again := f
	again.ID, again.CreatedAtMs = "fill_b", 6
	if err := s.RecordTradeFill(ctx, again); err != nil {
		t.Fatalf("re-recording the same fill: %v", err)
	}
	// A different result for the same transaction is a conflict.
	bad := f
	bad.AmountOut = "1"
	if err := s.RecordTradeFill(ctx, bad); !errors.Is(err, ErrFillConflict) {
		t.Errorf("conflicting fill: err = %v, want ErrFillConflict", err)
	}
	earlier := f
	earlier.ID, earlier.TxHash, earlier.Seq = "fill_0", [32]byte{2}, 9_000_000
	if err := s.RecordTradeFill(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListTradeFills(ctx, core.Sepolia, tradeOwner)
	if err != nil || len(list) != 2 || list[0].ID != "fill_0" || list[1].ID != "fill_a" {
		t.Fatalf("ListTradeFills = %+v, %v", list, err)
	}
	if list[1] != f {
		t.Errorf("stored fill = %+v, want %+v", list[1], f)
	}
	zero := f
	zero.ID, zero.TxHash, zero.AmountOut = "fill_z", [32]byte{3}, "0"
	if err := s.RecordTradeFill(ctx, zero); err == nil {
		t.Error("zero output accepted")
	}
}

func TestTradeOrderSlippageRoundTrip(t *testing.T) {
	s := openTradeStore(t)
	ctx := t.Context()
	o := sampleOrder()
	o.SlippageBps = 120
	if err := s.CreateTradeOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTradeOrder(ctx, o.ID)
	if err != nil || got.SlippageBps != 120 {
		t.Fatalf("get slippage = %d, %v; want 120", got.SlippageBps, err)
	}
	list, err := s.ListTradeOrders(ctx, o.ChainID, o.Owner, true)
	if err != nil || len(list) != 1 || list[0].SlippageBps != 120 {
		t.Fatalf("list = %+v, %v; want one order at 120 bps", list, err)
	}
}
