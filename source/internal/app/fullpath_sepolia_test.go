package app

import (
	"context"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// TestFullPathOnSepolia drives lending reads and a trading order through the
// same API path the desktop app uses (RPC profile with its URL in the secret
// store, openChain, verified reads, the order engine, and eth_simulateV1),
// against live Sepolia. It stops before the wallet: nothing is signed or sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com AL_TRADE_OWNER=0x... \
//	  go test -tags purego -run TestFullPathOnSepolia -v ./internal/app/
func TestFullPathOnSepolia(t *testing.T) {
	url, rawOwner := os.Getenv("AL_TRADE_SEPOLIA_RPC"), os.Getenv("AL_TRADE_OWNER")
	if url == "" || rawOwner == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC and AL_TRADE_OWNER (a funded Sepolia account)")
	}
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	id, err := secrets.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Put(ctx, id, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	origin := url
	if i := strings.Index(origin[len("https://"):], "/"); i >= 0 {
		origin = origin[:len("https://")+i]
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: origin, SecretRef: id, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: owner.Checksum()}); err != nil {
		t.Fatal(err)
	}

	// Lending reads: every allowlisted reserve verifies on chain.
	pos, err := h.api.GetLendingPosition(ctx, struct{}{})
	if err != nil {
		t.Fatalf("GetLendingPosition: %v", err)
	}
	if len(pos.Reserves) != 3 || pos.Block == 0 {
		t.Fatalf("lending position = %+v", pos)
	}
	for _, r := range pos.Reserves {
		t.Logf("lending %s: wallet %s, supplied %s, room %q (block %d)", r.Asset, r.Available, r.Supplied, r.SupplyRoom, pos.Block)
	}

	// Trading: an order whose price already holds triggers in the engine and prepares a simulated fill.
	pool, err := h.api.GetPoolState(ctx, V3PoolRequest{Fee: 3000})
	if err != nil {
		t.Fatal(err)
	}
	mark, err := parsePriceRatio(strings.ReplaceAll(pool.Price, ",", ""))
	if err != nil {
		t.Fatal(err)
	}
	trigger := new(big.Rat).Mul(mark, big.NewRat(9, 10)).FloatString(4)
	res, err := h.api.CreateOrder(ctx, CreateOrderRequest{
		Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.001",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: trigger, ExpiresInS: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.api.runTradeEngineOnce(ctx); err != nil {
		t.Fatalf("engine: %v", err)
	}
	o, _ := h.store.GetTradeOrder(ctx, res.Order.ID)
	if o.State != "triggered" {
		t.Fatalf("order after one engine pass: %s (%s)", o.State, o.Reason)
	}
	fill, err := h.api.PrepareOrderFill(ctx, OrderIDRequest{ID: o.ID})
	if err != nil {
		t.Fatalf("PrepareOrderFill: %v", err)
	}
	r := fill.Review
	if r.Calls != 1 || !r.PriceLimited || len(r.Warnings) != 1 || r.RiskHash == "" {
		t.Errorf("review = %+v", r)
	}
	t.Logf("fill review: sell %s wei ETH, min %s, simulated %s USDC base units on %d bps pool, max fee %s wei, block %d",
		r.AmountIn, r.MinOut, r.SimulatedOut, r.PoolFee/100, r.MaxNetworkFeeWei, r.Block)

	positions, err := h.api.GetPositions(ctx, GetPositionsRequest{})
	if err != nil || len(positions.Positions) != 1 {
		t.Fatalf("GetPositions = %+v, %v", positions, err)
	}
	t.Logf("trading position: USDC held %s", positions.Positions[0].Held)
}
