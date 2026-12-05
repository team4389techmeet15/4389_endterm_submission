package app

import (
	"context"
	"math/big"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/walletbridge"
)

func addrTopic(a core.Address) [32]byte {
	var t [32]byte
	copy(t[12:], a[:])
	return t
}

func amountData(n int64) []byte {
	d := make([]byte, 32)
	big.NewInt(n).FillBytes(d)
	return d
}

func TestFillAmountsFromLogs(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	usdc, _ := reg.BySymbol("USDC")
	owner := core.Address{19: 0x77}
	pool := v.Pools[1]
	buy := order.Spec{AssetIn: "ETH", AssetOut: "USDC"}
	logs := []fillLog{
		{v.WETH9, [][32]byte{topicWETHDeposit, addrTopic(v.Router)}, amountData(1_000)},
		{usdc.Address, [][32]byte{registry.TopicTransfer, addrTopic(pool.Address), addrTopic(owner)}, amountData(45)},
		{v.WETH9, [][32]byte{registry.TopicTransfer, addrTopic(v.Router), addrTopic(pool.Address)}, amountData(1_000)},
		{pool.Address, [][32]byte{{0xc4}}, nil}, // Swap
	}
	p, in, out, err := fillAmounts(reg, buy, owner, true, logs)
	if err != nil || p != pool.Address || in.Int64() != 1_000 || out.Int64() != 45 {
		t.Fatalf("buy: pool %s in %v out %v err %v", p.Checksum(), in, out, err)
	}
	sell := order.Spec{AssetIn: "USDC", AssetOut: "ETH"}
	logs = []fillLog{
		{usdc.Address, [][32]byte{registry.TopicApproval, addrTopic(owner), addrTopic(v.Router)}, amountData(45)},
		{usdc.Address, [][32]byte{registry.TopicTransfer, addrTopic(owner), addrTopic(pool.Address)}, amountData(45)},
		{pool.Address, [][32]byte{{0xc4}}, nil},
		{v.WETH9, [][32]byte{topicWETHWithdrawal, addrTopic(v.Router)}, amountData(990)},
	}
	if _, in, out, err := fillAmounts(reg, sell, owner, true, logs); err != nil || in.Int64() != 45 || out.Int64() != 990 {
		t.Fatalf("sell: in %v out %v err %v", in, out, err)
	}
	// A swap on a pool outside the venue is not a fill.
	logs[2].addr = core.Address{19: 0xee}
	if _, _, _, err := fillAmounts(reg, sell, owner, true, logs); err == nil {
		t.Error("fill on an unlisted pool accepted")
	}
	// Tokens moved for someone else do not count as the trader's.
	stranger := []fillLog{
		{usdc.Address, [][32]byte{registry.TopicTransfer, addrTopic(core.Address{19: 1}), addrTopic(pool.Address)}, amountData(45)},
		{pool.Address, [][32]byte{{0xc4}}, nil},
		{v.WETH9, [][32]byte{topicWETHWithdrawal, addrTopic(v.Router)}, amountData(990)},
	}
	if _, _, _, err := fillAmounts(reg, sell, owner, true, stranger); err == nil {
		t.Error("another account's transfer counted")
	}

	// A fill that another address sent, as a smart account's batch reaches the chain,
	// counts when the trader's tokens left into the pool and came back from it.
	weth := v.WETH9
	tokens := order.Spec{AssetIn: "USDC", AssetOut: "WETH"}
	bundled := []fillLog{
		{usdc.Address, [][32]byte{registry.TopicTransfer, addrTopic(owner), addrTopic(pool.Address)}, amountData(45)},
		{weth, [][32]byte{registry.TopicTransfer, addrTopic(pool.Address), addrTopic(owner)}, amountData(990)},
		{pool.Address, [][32]byte{{0xc4}}, nil},
	}
	if _, in, out, err := fillAmounts(reg, tokens, owner, false, bundled); err != nil || in.Int64() != 45 || out.Int64() != 990 {
		t.Fatalf("bundled token fill: in %v out %v err %v", in, out, err)
	}
	// The trader's tokens moving anywhere but the pool are not the fill.
	elsewhere := append([]fillLog(nil), bundled...)
	elsewhere[0].topics = [][32]byte{registry.TopicTransfer, addrTopic(owner), addrTopic(core.Address{19: 2})}
	if _, _, _, err := fillAmounts(reg, tokens, owner, false, elsewhere); err == nil {
		t.Error("a transfer outside the pool counted as the fill's input")
	}
	// An ETH side names nobody, so only the trader's own transaction proves it.
	if _, _, _, err := fillAmounts(reg, sell, owner, false, logs); err == nil {
		t.Error("an ETH fill from another sender counted")
	}
}

func TestRecordTradeWalletResult(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	res, err := h.api.CreateOrder(ctx, limitRequest())
	if err != nil {
		t.Fatal(err)
	}
	o, _ := h.store.GetTradeOrder(ctx, res.Order.ID)
	o, _ = h.api.moveOrder(ctx, o, order.Triggered, "price_reached")
	o, ok := h.api.moveOrder(ctx, o, order.Filling, "awaiting_wallet")
	if !ok {
		t.Fatal("could not move to filling")
	}
	next := o
	next.PendingOp = "op_test"
	o, err = h.store.UpdateTradeOrder(ctx, next, o.Revision)
	if err != nil {
		t.Fatal(err)
	}
	// An operation that belongs to no order is not handled here.
	if handled, _ := recordTradeWalletResult(ctx, h.api, walletbridge.Result{OperationID: "op_other"}); handled {
		t.Error("foreign operation handled")
	}
	hash := [32]byte{0xab}
	handled, err := recordTradeWalletResult(ctx, h.api, walletbridge.Result{
		OperationID: "op_test", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK,
		SignTx: &walletbridge.SignTxResult{TxHash: hash},
	})
	if !handled || err != nil {
		t.Fatalf("handled %v err %v", handled, err)
	}
	got, _ := h.store.GetTradeOrder(ctx, o.ID)
	if got.State != "filling" || got.PendingTx != hash || got.Reason != "submitted" {
		t.Fatalf("after wallet ok: %+v", got)
	}

	// A rejected wallet sends the order back to watching.
	next = got
	next.PendingTx, next.PendingOp = [32]byte{}, "op_reject"
	got, _ = h.store.UpdateTradeOrder(ctx, next, got.Revision)
	recordTradeWalletResult(ctx, h.api, walletbridge.Result{OperationID: "op_reject", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected})
	got, _ = h.store.GetTradeOrder(ctx, o.ID)
	if got.State != "armed" || got.Reason != "wallet_rejected" || got.PendingOp != "" {
		t.Fatalf("after wallet rejected: %+v", got)
	}

	// An error can hide a transaction that the wallet sent, so the order ends instead of
	// watching again and offering the same fill twice.
	got, _ = h.api.moveOrder(ctx, got, order.Triggered, "price_reached")
	got, _ = h.api.moveOrder(ctx, got, order.Filling, "awaiting_wallet")
	next = got
	next.PendingOp = "op_error"
	got, _ = h.store.UpdateTradeOrder(ctx, next, got.Revision)
	recordTradeWalletResult(ctx, h.api, walletbridge.Result{OperationID: "op_error", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusError})
	got, _ = h.store.GetTradeOrder(ctx, o.ID)
	if got.State != "failed" || got.Reason != "wallet_unknown" {
		t.Fatalf("after wallet error: %+v", got)
	}
}

func TestOCOSiblingsCancelled(t *testing.T) {
	h := tradeHarness(t, core.Sepolia)
	ctx := context.Background()
	mk := func(id string) store.TradeOrder {
		o := store.TradeOrder{
			ID: id, ChainID: core.Sepolia, Owner: mustOwner(t, h), Kind: "limit", AssetIn: "USDC", AssetOut: "ETH",
			AmountIn: "1000000", PriceBase: "ETH", PriceQuote: "USDC", PriceOp: "gte", Price: "50000", FillsTotal: 1,
			ExpiresAtMs: h.clock().UnixMilli() + 3_600_000, Mode: "wallet", OCOGroup: "grp", State: "armed", Revision: 1,
			CreatedAtMs: 1, UpdatedAtMs: 1,
		}
		if err := h.store.CreateTradeOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	a, b := mk("ord_a"), mk("ord_b")
	a.State = "filled"
	h.api.cancelOCOSiblings(ctx, a)
	got, _ := h.store.GetTradeOrder(ctx, b.ID)
	if got.State != "cancelled" || got.Reason != "oco_filled" {
		t.Fatalf("sibling = %+v", got)
	}
}

func mustOwner(t *testing.T, h *testHarness) core.Address {
	ws, err := h.store.GetWalletState(context.Background())
	if err != nil || ws == nil {
		t.Fatal("no wallet")
	}
	return ws.Address
}

// TestLimitFillOnSepolia builds and simulates a triggered limit order's fill on
// live Sepolia through eth_simulateV1: trigger read, fill build, independent
// decode, and the trade effects check. No Anvil; nothing is sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com go test -tags purego -run TestLimitFillOnSepolia ./internal/app/
func TestLimitFillOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC to a Sepolia RPC that supports eth_simulateV1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	readEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: forkJournal{}}, egress.PurposeRPC)
	simEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: forkJournal{}}, egress.PurposeSim)
	defer readEP.Close()
	defer simEP.Close()
	readClient, _ := rpc.New(readEP)
	simClient, _ := rpc.New(simEP)
	reader, err := read.NewReader(readClient, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	// AL_TRADE_OWNER simulates from another funded Sepolia account instead.
	if raw := os.Getenv("AL_TRADE_OWNER"); raw != "" {
		var err error
		if owner, err = core.ParseAddress(raw); err != nil {
			t.Fatal(err)
		}
	}

	cases := []CreateOrderRequest{
		// Live conditions are pinned relative to the observed TWAP below.
		{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.0001", PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "40000", ExpiresInS: 3600},
		// Sell 0.5 USDC for ETH once ETH is at most 50,000 USDC, paying no more than 50,000.
		{Kind: "limit", AssetIn: "USDC", AssetOut: "ETH", AmountIn: "0.5", PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "50000", ExpiresInS: 3600},
		// The first real test: 10 USDC for ETH (only when AL_TRADE_OWNER holds it).
		{Kind: "limit", AssetIn: "USDC", AssetOut: "ETH", AmountIn: "10", PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "50000", ExpiresInS: 3600},
		// Stop-loss on ETH: sell once ETH is at most 50,000, accepting no worse than 40,000.
		{Kind: "stop_loss", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.0001", PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "50000", Floor: "40000", ExpiresInS: 3600},
		// One period of a DCA with no price condition: 0.5% below the quote.
		{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.0001", PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 3600, Fills: 3, ExpiresInS: 4 * 3600},
	}
	for _, req := range cases {
		if req.AmountIn == "10" && os.Getenv("AL_TRADE_OWNER") == "" {
			continue
		}
		spec, err := specFromRequest(reg, req, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var m orderMarket
		if _, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
			var err error
			m, err = readOrderMarket(ctx, p, reg, spec)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		switch req.Op {
		case "gte":
			spec.Price = new(big.Rat).Mul(m.Twap, big.NewRat(9, 10))
		case "lte":
			spec.Price = new(big.Rat).Mul(m.Twap, big.NewRat(11, 10))
		}
		if req.Floor != "" {
			spec.Floor = new(big.Rat).Mul(m.Twap, big.NewRat(9, 10))
		}
		if req.Op != "" {
			if _, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
				var err error
				m, err = readOrderMarket(ctx, p, reg, spec)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		if d := decideArmed(spec, store.TradeOrder{ExpiresAtMs: spec.ExpiresAtMs}, m, time.Now().UnixMilli()); d.Next != order.Triggered {
			t.Fatalf("%s->%s did not trigger: %+v (twap %s)", spec.AssetIn, spec.AssetOut, d, m.Twap.FloatString(2))
		}
		f, err := buildOrderFill(reg, spec, m, owner)
		if err != nil {
			t.Fatal(err)
		}
		if (f.SqrtLimit.Sign() != 0) != (spec.WorstPrice() != nil) {
			t.Errorf("%s: price limit %s with worst price %v", spec.Kind, f.SqrtLimit, spec.WorstPrice())
		}
		approve, call, err := venue.BuildFill(v, f)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := venue.DecodeFill(v, approve, call); err != nil || !sameFill(back, f) {
			t.Fatalf("decode: %+v %v", back, err)
		}
		tr := sim.TradeRequest{ChainID: core.Sepolia, Head: m.Head, From: owner, Registry: reg, Spender: v.Router, AmountIn: f.AmountIn, MinOut: f.MinOut}
		if approve != nil {
			tr.Calls = append(tr.Calls, sim.TradeCall{To: approve.To, Value: approve.Value, Data: approve.Data})
			tr.TokenIn = f.TokenIn
		}
		tr.Calls = append(tr.Calls, sim.TradeCall{To: call.To, Value: call.Value, Data: call.Data})
		if f.Shape != venue.ShapeETHOut {
			tr.TokenOut = f.TokenOut
		}
		res, err := sim.SimulateTrade(ctx, simClient, tr)
		if err != nil {
			t.Fatalf("%s->%s simulation: %v %+v", spec.AssetIn, spec.AssetOut, err, res.Differences)
		}
		if res.AmountOut.Cmp(f.MinOut) < 0 {
			t.Errorf("simulated %s below the limit minimum %s", res.AmountOut, f.MinOut)
		}
		t.Logf("%s %s %s -> %s: min %s simulated %s on fee %d (twap %s USDC per ETH)", spec.Kind, req.AmountIn, spec.AssetIn, spec.AssetOut, f.MinOut, res.AmountOut, f.Pool.Fee, m.Twap.FloatString(2))
	}
}
