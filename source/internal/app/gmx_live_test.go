package app

import (
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
	"context"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGMXLiveOrderPipeline(t *testing.T) {
	if os.Getenv("AL_GMX_LIVE") == "" {
		t.Skip("set AL_GMX_LIVE")
	}
	h := newTestHarness(t)
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	chain := uint64(core.Sepolia)
	if e := h.store.SetWalletState(context.Background(), store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain}); e != nil {
		t.Fatal(e)
	}
	b := &fakeActionBridge{}
	h.api.actionBridge = b
	price, pe := h.api.gmxPrice(context.Background(), gmx.WETH)
	fee, maxFee, fe := h.api.gmxExecutionFee(context.Background(), gmx.MarketIncrease)
	t.Logf("price=%v pe=%v fee=%v maxFee=%v fe=%v", price, pe, fee, maxFee, fe)
	if pe == nil && fe == nil {
		call, _ := gmx.BuildOrder(gmx.Order{Owner: owner, Market: gmx.ETHMarket, Kind: gmx.MarketIncrease, IsLong: true, CollateralWei: big.NewInt(1e14), SizeDeltaUSD: new(big.Int).Mul(price, big.NewInt(2_000_000_000_000_000)), TriggerPrice: new(big.Int), AcceptablePrice: new(big.Int).Mul(price, big.NewInt(10_100)), ExecutionFee: fee})
		t.Logf("direct simulation: %v", h.api.simulateGMXOrder(context.Background(), owner, call, maxFee))
	}
	op, e := h.api.RequestGMXOrder(context.Background(), GMXOrderRequest{Action: "open", Market: "ETH", Side: "long", Collateral: "100000000000000", Leverage: "2"})
	if e != nil {
		t.Fatal(e)
	}
	if op.TargetChainID != 421614 || len(b.signTx) != 1 {
		t.Fatalf("operation %+v calls %d", op, len(b.signTx))
	}
	r := b.signTx[0]
	if r.Summary.Kind != "gmx_order" || r.Summary.Recipient != owner.Checksum() || r.To != "0x3Fb6d5429612588510341eA60AacC282dB264295" || r.ValueWei.BigInt().Sign() <= 0 {
		t.Fatalf("request %+v", r)
	}
}

// TestGMXLiveChatClose runs the gmx_action tool and simulates a decrease against
// the existing test position. The fake bridge records the request without signing.
func TestGMXLiveChatClose(t *testing.T) {
	if os.Getenv("AL_GMX_LIVE") != "1" {
		t.Skip("set AL_GMX_LIVE=1 to simulate a close against a live test position")
	}
	h := newTestHarness(t)
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge
	reply := runDefiToolCtx(t, ctx, h, "gmx_action", `{"action":"close_half","market":"ETH","side":"long"}`)
	if !strings.Contains(reply, "close half of your GMX ETH long") || len(bridge.signTx) != 1 {
		t.Fatalf("reply %q, wallet requests %d", reply, len(bridge.signTx))
	}
	req := bridge.signTx[0]
	if req.ChainID != gmx.ChainID || req.Summary.OrderType != uint8(gmx.MarketDecrease) || req.Summary.Amount != "0" {
		t.Fatalf("unexpected close request: %+v", req.Summary)
	}
}

// TestGMXLiveChatFunding simulates the canonical bridge from the bridge_action
// tool. The fake browser bridge never signs the deposit.
func TestGMXLiveChatFunding(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("AL_TRADE_SEPOLIA_RPC"))
	if os.Getenv("AL_GMX_LIVE") != "1" || url == "" {
		t.Skip("set AL_GMX_LIVE=1 and AL_TRADE_SEPOLIA_RPC")
	}
	h := newTestHarness(t)
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain}); err != nil {
		t.Fatal(err)
	}
	ref, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: url, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge
	toolCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	reply := runDefiToolCtx(t, toolCtx, h, "bridge_action", `{"action":"bridge_eth","destination":"Arbitrum Sepolia","amount":"0.01"}`)
	if !strings.Contains(reply, "Opened your browser wallet") || !strings.Contains(reply, "Arbitrum Sepolia") || len(bridge.signTx) != 1 {
		t.Fatalf("reply %q; requests %d", reply, len(bridge.signTx))
	}
	req := bridge.signTx[0]
	destination, _ := xchain.DestinationFor(xchain.ArbitrumSepolia)
	if req.ChainID != core.Sepolia || req.To != destination.Bridge.Checksum() || req.Summary.Recipient != owner.Checksum() ||
		req.Summary.Kind != "bridge_deposit" || req.ValueWei.BigInt().Cmp(big.NewInt(10_000_000_000_000_000)) <= 0 {
		t.Fatalf("unexpected bridge request: %+v", req.Summary)
	}
}

// This checks the live take-profit simulation with a fake wallet bridge; no transaction is signed.
func TestGMXLiveTakeProfit(t *testing.T) {
	if os.Getenv("AL_GMX_LIVE") != "1" {
		t.Skip("set AL_GMX_LIVE=1")
	}
	h := newTestHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge
	reply := runDefiToolCtx(t, ctx, h, "gmx_action", `{"action":"take_profit","market":"ETH","side":"long","trigger_price":"2200"}`)
	if !strings.Contains(reply, "set a take-profit on your GMX ETH long") || len(bridge.signTx) != 1 {
		t.Fatalf("reply %q; requests %d", reply, len(bridge.signTx))
	}
	if bridge.signTx[0].Summary.OrderType != uint8(gmx.LimitDecrease) {
		t.Fatal("incorrect order type")
	}
}
