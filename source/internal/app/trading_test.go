package app

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"regexp"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
)

func TestPositionsToolSchema(t *testing.T) {
	s := schema(``, ``)
	if err := model.CheckSchema(s); err != nil {
		t.Fatalf("get_positions schema: %v", err)
	}
	if err := model.ValidateArgs(s, json.RawMessage(`{}`)); err != nil {
		t.Errorf("empty args refused: %v", err)
	}
	if err := model.ValidateArgs(s, json.RawMessage(`{"account":"[ADDR_1]"}`)); err == nil {
		t.Error("extra argument accepted")
	}
	for text, want := range map[string]bool{
		"how is my portfolio doing": true, "show my p&l": true, "what is my usdc position": true,
		"send 1 eth to [addr_1]": false, "what is my balance": false,
	} {
		if got := wantsPositions(text); got != want {
			t.Errorf("wantsPositions(%q) = %v, want %v", text, got, want)
		}
	}
}

// A signed amount such as a P&L keeps its sign outside the exact value or the handle.
func TestSignedAmountKeepsTheSignOutsideTheHandle(t *testing.T) {
	local, hosted := defiScopes(t, newTestHarness(t))
	for _, c := range []struct {
		scope *toolScope
		want  string
	}{{local, `^-1\.5 ETH$`}, {hosted, `^-\[AMT_[1-9][0-9]*\] ETH$`}} {
		var got string
		a := c.scope.out.amounts()
		a.signed(big.NewInt(-1_500_000_000_000_000_000), 18, "ETH", func(v string) { got = v })
		if _, err := a.register(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(c.want).MatchString(got) {
			t.Errorf("signed = %q, want %s", got, c.want)
		}
	}
}

// TestPositionsOnSepolia records one sample fill for a Sepolia account and
// checks the position, cost, and mark through the production read stack on
// live Sepolia. Nothing is sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com go test -tags purego -run TestPositionsOnSepolia ./internal/app/
func TestPositionsOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC to a Sepolia RPC")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &API{store: st}
	reader := liveReader(t, url)
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	// A Sepolia account that holds a little USDC (checked 2026-11-26).
	user, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")

	empty, err := a.positions(ctx, reader, reg, user)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Positions) != 1 || empty.Positions[0].Asset != "USDC" || empty.Positions[0].Tracked != "0" {
		t.Fatalf("empty ledger positions = %+v", empty.Positions)
	}
	// A sample fill: 0.00001 ETH bought 0.4 USDC.
	cost, got := big.NewInt(10_000_000_000_000), big.NewInt(400_000)
	if err := st.RecordTradeFill(ctx, store.TradeFill{
		ID: "fill_sample", ChainID: core.Sepolia, Owner: user, TxHash: [32]byte{1}, BlockNumber: 1, Seq: 1,
		Pool: v.Pools[1].Address, AssetIn: "ETH", AmountIn: cost.String(), AssetOut: "USDC", AmountOut: got.String(),
		FeeWei: "100", CreatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := a.positions(ctx, reader, reg, user)
	if err != nil {
		t.Fatal(err)
	}
	p := res.Positions[0]
	if p.Tracked != got.String() || p.CostWei != cost.String() || p.Fills != 1 || p.FeesWei != "100" {
		t.Fatalf("position = %+v", p)
	}
	exit, ok := new(big.Int).SetString(p.ExitValueWei, 10)
	if !ok || exit.Sign() <= 0 {
		t.Fatalf("no exit value: %+v", p)
	}
	unreal, _ := new(big.Int).SetString(p.UnrealizedWei, 10)
	if new(big.Int).Sub(exit, cost).Cmp(unreal) != 0 {
		t.Errorf("unrealized %s != exit %s - cost %s", unreal, exit, cost)
	}
	t.Logf("held %s, tracked %s USDC base units; cost %s wei, exit %s wei, unrealized %s wei; entry %s, mark %s USDC per ETH at block %d",
		p.Held, p.Tracked, p.CostWei, p.ExitValueWei, p.UnrealizedWei, p.EntryPrice, p.MarkPrice, res.Block)
}

// liveReader builds the production read stack on a live RPC.
func liveReader(t *testing.T, url string) *read.Reader {
	t.Helper()
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: forkJournal{}}, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

type forkJournal struct{}

func (forkJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (forkJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// TestOrderTriggerOnSepolia reads the market for two limit orders on live
// Sepolia: one whose price already holds and one that does not.
func TestOrderTriggerOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC to a Sepolia RPC")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	reader := liveReader(t, url)
	reg, _ := registry.Load(core.Sepolia)
	now := time.Now()
	check := func(limit string) (orderMarket, orderDecision) {
		req := CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
			PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: limit, ExpiresInS: 3600}
		spec, err := specFromRequest(reg, req, now)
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
		o := store.TradeOrder{State: "armed", ExpiresAtMs: spec.ExpiresAtMs}
		return m, decideArmed(spec, o, m, now.UnixMilli())
	}
	// The Sepolia pool price moves, so the limits are set from the live TWAP: 60% of it is
	// below the market and 150% of it is above.
	m, _ := check("1")
	below := new(big.Rat).Mul(m.Twap, big.NewRat(3, 5)).FloatString(0)
	above := new(big.Rat).Mul(m.Twap, big.NewRat(3, 2)).FloatString(0)
	m, d := check(below)
	t.Logf("TWAP %s USDC per ETH on fee %d; quote %s for 0.01 ETH; min %s", m.Twap.FloatString(2), m.Quote.Pool.Fee, m.Quote.AmountOut, m.MinOut)
	if d.Next != order.Triggered {
		t.Errorf("limit %s below the market: %+v", below, d)
	}
	if _, d := check(above); d.Next != order.Armed || d.Reason != "waiting_price" {
		t.Errorf("limit %s above the market: %+v", above, d)
	}
}
